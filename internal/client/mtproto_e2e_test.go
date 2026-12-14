package client

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	cryptoRand "crypto/rand"
	"encoding/base64"
	"io"
	"math/rand"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/sartoopjj/thefeed/internal/protocol"
	"github.com/sartoopjj/thefeed/internal/server"
)

// echoDC stands in for a Telegram data centre: it accepts one TCP connection
// and echoes the byte stream back. The tunnel is transport-agnostic, so an
// echo is enough to prove the whole path carries a stream intact.
type echoDC struct {
	ln net.Listener
}

func newEchoDC(t *testing.T) *echoDC {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &echoDC{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				io.Copy(c, c)
			}(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return d
}

func (d *echoDC) addr() string { return d.ln.Addr().String() }

// End-to-end: a real Fetcher driving real sealed cells over a real loopback
// DNS server, into the relay, out to a stand-in data centre, and back. This is
// the piece neither the protocol tests nor the relay tests cover -- they each
// stub the other side.
func TestMTProtoTunnelEndToEndOverDNS(t *testing.T) {
	for _, tc := range []struct {
		name       string
		drop, high int
	}{
		{"clean", 0, 0}, {"loss3", 3, 1000}, {"loss10", 10, 1000}, {"liveProfile", 10, 800},
	} {
		t.Run(tc.name, func(t *testing.T) { testTunnelDNS(t, tc.drop, tc.high, 0, protocol.QuerySingleLabel) })
	}
}

func TestAutoLimitedDNS(t *testing.T) {
	t.Run("standard", func(t *testing.T) { testTunnelDNS(t, 3, 800, protocol.ChatCellPlainSize, protocol.QuerySingleLabel) })
	t.Run("compact", func(t *testing.T) { testTunnelDNS(t, 10, 800, mtpCompact, protocol.QueryMultiLabel) })
}

func testTunnelDNS(t *testing.T, drop, high, limit int, mode protocol.QueryEncoding) {
	const passphrase = "mtp-e2e-pass"
	const feedDomain = "t.example.com"
	const mtpDomain = "m.example.com"
	const dcID = 2

	signPub, signKey, err := ed25519.GenerateKey(cryptoRand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdh.X25519().GenerateKey(cryptoRand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	qk, rk, err := protocol.DeriveKeys(passphrase)
	if err != nil {
		t.Fatal(err)
	}

	dc := newEchoDC(t)
	relay := server.NewMTProtoRelay(server.MTProtoConfig{
		Enabled:     true,
		Domains:     []string{mtpDomain},
		Ek:          ek,
		QueryKey:    qk,
		IdleTTL:     time.Minute,
		DialTimeout: 5 * time.Second,
		DCAddrs:     map[uint8]string{dcID: dc.addr()},
	})
	if relay == nil {
		t.Fatal("relay not created")
	}

	feed := server.NewFeed(nil)
	feed.SetSigningKey(signKey)
	feed.SetMTProtoAvailable(true)
	feed.SetMTProtoInfoPayload(protocol.EncodeMTPInfo(relay.Info()))

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dnsSrv := server.NewDNSServer(addr, feedDomain, feed, qk, rk, protocol.DefaultMaxPadding, nil, false, "", nil, false)
	if err := dnsSrv.SetMTProtoRelay(relay); err != nil {
		t.Fatal(err)
	}
	go dnsSrv.ListenAndServe(ctx)

	f, err := NewFetcher(feedDomain, passphrase, []string{addr})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetServerPublicKey(base64.RawURLEncoding.EncodeToString(signPub)); err != nil {
		t.Fatal(err)
	}
	f.SetActiveResolvers([]string{addr})
	f.SetScatter(1)
	f.SetTimeout(3 * time.Second)
	f.SetNoiseDisabled(true)
	// Scale dnslag delays by 100 for CI. Allow scheduling slack on busy builders.
	var mu sync.Mutex
	var queries, lost, blocked int
	maxName := 0
	if limit > 0 {
		f.SetQueryMode(mode)
		name, e := protocol.EncodeChatCell(qk, mode, [protocol.ChatSelectorSize]byte{}, 0, make([]byte, limit+protocol.ChatSealTagSize), mtpDomain)
		if e != nil {
			t.Fatal(e)
		}
		maxName = len(strings.TrimSuffix(name, "."))
	}
	rng := rand.New(rand.NewSource(42))
	exchange := f.exchangeFn
	if high > 0 {
		f.SetTimeout(100 * time.Millisecond)
		f.exchangeFn = func(ctx context.Context, m *dns.Msg, addr string) (*dns.Msg, time.Duration, error) {
			mu.Lock()
			queries++
			delay := time.Duration(100+rng.Intn(high-100)) * time.Millisecond / 100
			swallow := rng.Intn(100) < drop
			name := strings.TrimSuffix(m.Question[0].Name, ".")
			if maxName > 0 && strings.HasSuffix(name, "."+mtpDomain) && len(name) > maxName {
				blocked++
				swallow = true
			}
			if swallow {
				lost++
			}
			mu.Unlock()
			if swallow {
				<-ctx.Done()
				return nil, 0, ctx.Err()
			}
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
			return exchange(ctx, m, addr)
		}
	}
	f.Start(ctx)

	// Discover the tunnel the way a real client does: fetch the signed
	// capability payload over DNS and verify it against the pinned key.
	var info *protocol.MTPInfo
	for i := 0; i < 40; i++ {
		dctx, c := context.WithTimeout(ctx, 3*time.Second)
		info, err = FetchMTProtoInfo(dctx, f)
		c()
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("tunnel discovery over DNS failed: %v", err)
	}
	if !info.Enabled || len(info.Domains) == 0 {
		t.Fatalf("discovered an unusable tunnel: %+v", info)
	}
	if string(info.EkPub) != string(ek.PublicKey().Bytes()) {
		t.Fatal("discovered handshake key does not match the server's")
	}
	if info.Domains[0] != mtpDomain {
		t.Fatalf("discovered domain %q, want %q", info.Domains[0], mtpDomain)
	}

	sess, err := NewMTProtoSessionOn(f, info, MTProtoAuto)
	if err != nil {
		t.Fatal(err)
	}

	// Handshake on the discovered domain.
	var hsErr error
	for i := 0; i < 40; i++ {
		hctx, c := context.WithTimeout(ctx, 3*time.Second)
		hsErr = sess.Handshake(hctx)
		c()
		if hsErr == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if hsErr != nil {
		t.Fatalf("handshake over DNS failed: %v", hsErr)
	}
	if !sess.Live() {
		t.Fatal("session not live after handshake")
	}

	started := time.Now()
	conn, err := sess.DialTunnel(ctx, dcID, TunnelOptions{
		Window:      30,
		IdlePoll:    50 * time.Millisecond,
		MaxIdlePoll: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("dial tunnel: %v", err)
	}
	defer conn.Close()

	// A message longer than one cell, so fragmentation and the ARQ both run.
	// Carried in the framing the tunnel is built for: message boundaries are
	// what tell the relay when to deliver.
	size := 4096
	if limit > 0 {
		size = 256
	}
	body := make([]byte, size)
	if _, err := cryptoRand.Read(body); err != nil {
		t.Fatal(err)
	}
	payload := abridgedFrame(body)
	conn.SetDeadline(time.Now().Add(90 * time.Second))
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write through the tunnel: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read back through the tunnel: %v", err)
	}
	for i := range payload {
		if got[i] != payload[i] {
			t.Fatalf("stream corrupted at byte %d of %d", i, len(payload))
		}
	}

	mu.Lock()
	if high > 0 {
		t.Logf("%d bytes in %v, %d queries including setup, %d dropped (%d over length cap)", size, time.Since(started), queries, lost, blocked)
	}
	if limit > 0 && (blocked == 0 || lost <= blocked || sess.Chunk() > protocol.MTPChunkSize(limit)) {
		t.Error("length cap, independent packet loss or fallback not exercised")
	}
	mu.Unlock()
	if active, _ := relay.Stats(); active != 1 {
		t.Fatalf("relay reports %d active tunnels, want 1", active)
	}
}
