package client

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sartoopjj/thefeed/internal/protocol"
	"github.com/sartoopjj/thefeed/internal/server"
)

// Exercise the actual sealed handshake, relay, frame flushing and cumulative
// ACKs. A resolver can discard a question OR lose its answer after delivery.
func TestTunnelQuerySizes(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		budget, limit, after, want int
	}{
		{"compact", 8, 8, 8, 3}, {"standard", 15, 15, 15, 10}, {"wide", 21, 21, 21, 16},
		{"auto-wide", MTProtoAuto, 21, 21, 16}, {"auto-standard", MTProtoAuto, 15, 15, 10},
		{"auto-compact", MTProtoAuto, 8, 8, 3}, {"change-in-flight", MTProtoAuto, 21, 8, 3},
		{"short-outage", MTProtoAuto, 21, 21, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ek, err := ecdh.X25519().GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			qk, _, err := protocol.DeriveKeys("size-test")
			if err != nil {
				t.Fatal(err)
			}
			const domain = "m.example.com"
			dc := newEchoDC(t)
			relay := server.NewMTProtoRelay(server.MTProtoConfig{Enabled: true, Domains: []string{domain}, Ek: ek, QueryKey: qk, IdleTTL: time.Minute, DialTimeout: time.Second, DCAddrs: map[uint8]string{2: dc.addr()}})
			info := relay.Info()
			var limit atomic.Int32
			var outage atomic.Bool
			limit.Store(int32(tc.limit))
			var mu sync.Mutex
			seen := map[[2]uint32][]byte{}
			var dropped, delivered atomic.Int32
			query := func(ctx context.Context, name string) ([]byte, error) {
				ref, ctr, p, err := protocol.DecodeChatCell(qk, name, domain)
				if err != nil {
					return nil, err
				}
				id := [2]uint32{uint32(ref[0])<<16 | uint32(ref[1])<<8 | uint32(ref[2]), ctr}
				mu.Lock()
				if prior, ok := seen[id]; ok && !bytes.Equal(prior, p) {
					t.Error("changed ciphertext at reused counter")
				}
				seen[id] = p
				mu.Unlock()
				if outage.Load() {
					dropped.Add(1)
					return nil, context.DeadlineExceeded
				}
				if len(p) > int(limit.Load())+protocol.ChatSealTagSize {
					if tc.budget != MTProtoAuto {
						t.Errorf("fixed budget exceeded: %d", len(p))
					}
					// One lost answer leaves an old-size cell buffered beyond a gap.
					if tc.after != tc.limit && len(p) == protocol.ChatCellPlainMax+protocol.ChatSealTagSize &&
						ctr > 2 && delivered.CompareAndSwap(0, 1) {
						relay.HandleCell(ref, ctr, p, domain, time.Now())
					}
					dropped.Add(1)
					return nil, context.DeadlineExceeded
				}
				return relay.HandleCell(ref, ctr, p, domain, time.Now()), nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			s, err := NewMTProtoSession(query, qk, protocol.QuerySingleLabel, &info, tc.budget)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Handshake(ctx); err != nil {
				t.Fatal(err)
			}
			conn, err := s.DialTunnel(ctx, 2, TunnelOptions{Window: 6, IdlePoll: 10 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseLocal()
			limit.Store(int32(tc.after))
			if tc.name == "short-outage" {
				outage.Store(true)
				recover := time.AfterFunc(4*time.Second, func() { outage.Store(false) })
				defer recover.Stop()
			}
			if tc.after != tc.limit {
				conn.mu.Lock()
				conn.lastCellOK = time.Now().Add(-mtpSizeCheckAfter)
				conn.mu.Unlock()
			}
			conn.SetDeadline(time.Now().Add(15 * time.Second))
			for _, n := range []int{380, 80} {
				body := make([]byte, n)
				rand.Read(body)
				msg := abridgedFrame(body)
				if _, err := conn.Write(msg); err != nil {
					t.Fatal(err)
				}
				got := make([]byte, len(msg))
				if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, msg) {
					t.Fatal("stream mismatch", err)
				}
			}
			if s.Chunk() != tc.want {
				t.Fatalf("chunk %d want %d", s.Chunk(), tc.want)
			}
			if tc.budget == MTProtoAuto && tc.after < 21 && dropped.Load() == 0 {
				t.Fatal("length filter not exercised")
			}
			if tc.name == "short-outage" && dropped.Load() < 3 {
				t.Fatal("outage did not exercise the old downgrade threshold")
			}
			if tc.after != tc.limit && delivered.Load() == 0 {
				t.Fatal("missing lost answer")
			}
		})
	}
}

func TestAutoHandshakeCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	info := protocol.MTPInfo{Enabled: true, Domains: []string{"m.example.com"}}
	ek, _ := ecdh.X25519().GenerateKey(rand.Reader)
	info.EkPub = ek.PublicKey().Bytes()
	info.MaxVersion = protocol.MTProtoVersion
	s, err := NewMTProtoSession(func(context.Context, string) ([]byte, error) { calls++; cancel(); return nil, context.Canceled }, [protocol.KeySize]byte{}, protocol.QuerySingleLabel, &info, MTProtoAuto)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Handshake(ctx); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal(err, calls)
	}
}

// A probe uses an existing poll. A malformed, forged or stale answer must
// never increase the budget, even if the resolver returned a DNS success.
func TestAutoSizeProbeAuthentication(t *testing.T) {
	const domain = "m.example.com"
	s := &MTProtoSession{live: true, auto: true, budget: mtpCompact, chunk: 16, mode: protocol.QuerySingleLabel, info: &protocol.MTPInfo{Domains: []string{domain}}}
	var corrupt bool
	var sizes []int
	s.query = func(ctx context.Context, name string) ([]byte, error) {
		ref, ctr, p, err := protocol.DecodeChatCell(s.queryKey, name, domain)
		if err != nil {
			return nil, err
		}
		sizes = append(sizes, len(p)-protocol.ChatSealTagSize)
		if int(ctr) != len(sizes)-1 {
			t.Fatalf("counter %d", ctr)
		}
		b := protocol.SealChatResponse(s.ks, ref, ctr, protocol.MTPStatusOK, protocol.BuildMTPReply(protocol.MTPReply{}))
		if corrupt {
			b[len(b)-1] ^= 1
		}
		return b, nil
	}
	poll := func() error { _, err := s.Exchange(t.Context(), protocol.BuildMTPPoll(0)); return err }
	corrupt = true
	if err := poll(); !errors.Is(err, ErrMTProtoBadReply) || s.Chunk() != 3 {
		t.Fatal(err, s.Chunk())
	}
	corrupt = false
	if err := poll(); err != nil || s.Chunk() != 3 || sizes[1] > mtpCompact {
		t.Fatal(err, sizes)
	}
	for _, want := range []int{10, 16} {
		s.probeAfter = time.Time{}
		before := time.Now()
		if err := poll(); err != nil || s.Chunk() != want || sizes[len(sizes)-1] != want+protocol.MTPDataHeader {
			t.Fatal(err, sizes)
		}
		if s.probeStep != 0 || s.probeAfter.Before(before.Add(2*time.Minute)) || s.probeAfter.After(time.Now().Add(2*time.Minute)) {
			t.Fatal("authenticated promotion did not reset the probe interval")
		}
	}
}

func TestAutoSlowResolverStillTriesCompact(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const domain = "m.example.com"
		ek, _ := ecdh.X25519().GenerateKey(rand.Reader)
		info := protocol.MTPInfo{Enabled: true, Domains: []string{domain}, MaxVersion: protocol.MTProtoVersion, EkPub: ek.PublicKey().Bytes()}
		var key [protocol.KeySize]byte
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		compact := false
		s, err := NewMTProtoSession(func(ctx context.Context, name string) ([]byte, error) {
			_, _, p, err := protocol.DecodeChatCell(key, name, domain)
			if err != nil {
				t.Fatal(err)
			}
			if len(p) <= mtpCompact+protocol.ChatSealTagSize {
				compact = true
				cancel()
				return nil, ctx.Err()
			}
			select {
			case <-time.After(15 * time.Second):
				return nil, context.DeadlineExceeded
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, key, protocol.QuerySingleLabel, &info, MTProtoAuto)
		if err != nil {
			t.Fatal(err)
		}
		err = s.Handshake(ctx)
		if !compact || !errors.Is(err, context.Canceled) {
			t.Fatalf("compact reached %t, error %v", compact, err)
		}
	})
}

func TestAutoProbeBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &MTProtoSession{auto: true, budget: protocol.ChatCellPlainMax}
		if !s.shrink() {
			t.Fatal("expected Standard")
		}
		for _, delay := range []time.Duration{2, 5, 15, 30, 30} {
			time.Sleep(delay*time.Minute - time.Nanosecond)
			if s.probeLocked(protocol.MTPOpPoll) != 0 {
				t.Fatalf("probe before %d minutes", delay)
			}
			time.Sleep(time.Nanosecond)
			if s.probeLocked(protocol.MTPOpData) != 0 || s.probeLocked(protocol.MTPOpRead) != 0 {
				t.Fatal("unexpected data probe")
			}
			if s.probeLocked(protocol.MTPOpPoll) != protocol.ChatCellPlainMax || s.probeLocked(protocol.MTPOpPoll) != 0 {
				t.Fatal("missing or duplicate probe", delay)
			}
		}
		if !s.shrink() {
			t.Fatal("expected Compact")
		}
		time.Sleep(2 * time.Minute)
		if s.probeLocked(protocol.MTPOpPoll) != protocol.ChatCellPlainSize {
			t.Fatal("new size did not reset timer")
		}
	})
}

func TestAutoProbePathChange(t *testing.T) {
	f := &Fetcher{}
	f.SetActiveResolvers([]string{"a", "b"})
	s := &MTProtoSession{auto: true, budget: protocol.ChatCellPlainMax, pathVersion: f.tunnelPath.Load}
	s.shrink()
	poll := func() int { return s.probeLocked(protocol.MTPOpPoll) }
	f.RefreshTunnelPath([]string{"b", "a"}, false)
	if poll() != 0 {
		t.Fatal("order change triggered probe")
	}
	f.RefreshTunnelPath([]string{"c"}, false)
	if poll() != protocol.ChatCellPlainMax || poll() != 0 || f.Resolvers()[0] != "c" {
		t.Fatal("resolver change")
	}
	f.RefreshTunnelPath(nil, true)
	if poll() != protocol.ChatCellPlainMax || poll() != 0 {
		t.Fatal("network change")
	}
}

func TestAutoHandshakeFitsLongDomains(t *testing.T) {
	const label = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	longDomain := label + "." + label + "." + label + "." + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.example"
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	info := protocol.MTPInfo{Enabled: true, Domains: []string{"m.example.com", longDomain}, MaxVersion: protocol.MTProtoVersion, EkPub: key.PublicKey().Bytes()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var sizes []int
	var qk [protocol.KeySize]byte
	s, err := NewMTProtoSession(func(_ context.Context, name string) ([]byte, error) {
		_, _, p, err := protocol.DecodeChatCell(qk, name, info.Domains[0])
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(p))
		cancel()
		return nil, context.Canceled
	}, qk, protocol.QuerySingleLabel, &info, MTProtoAuto)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Handshake(ctx); !errors.Is(err, context.Canceled) || len(sizes) != 1 || sizes[0] != mtpCompact+protocol.ChatSealTagSize {
		t.Fatal(err, sizes)
	}
}

func TestAutoShrinkRequiresSustainedSizeSpecificLoss(t *testing.T) {
	for _, tc := range []struct {
		name      string
		silence   time.Duration
		limit     int
		wantProbe []int
		shrink    int
	}{
		{"brief blackout", 5 * time.Second, 0, nil, 0},
		{"ordinary outage", mtpSizeCheckAfter, 0, []int{15, 8}, 0},
		{"both sizes working again", mtpSizeCheckAfter, 21, []int{15, 21}, 0},
		{"wide questions filtered", mtpSizeCheckAfter, 15, []int{15, 21}, 15},
		{"only compact fits", mtpSizeCheckAfter, 8, []int{15, 8, 21}, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const domain = "m.example.com"
				s := &MTProtoSession{
					live: true, auto: true, budget: protocol.ChatCellPlainMax,
					chunk: 16, mode: protocol.QuerySingleLabel, info: &protocol.MTPInfo{Domains: []string{domain}},
				}
				var probed []int
				s.query = func(_ context.Context, name string) ([]byte, error) {
					ref, ctr, p, err := protocol.DecodeChatCell(s.queryKey, name, domain)
					if err != nil {
						return nil, err
					}
					size := len(p) - protocol.ChatSealTagSize
					probed = append(probed, size)
					if size > tc.limit {
						return nil, context.DeadlineExceeded
					}
					return protocol.SealChatResponse(s.ks, ref, ctr, protocol.MTPStatusOK,
						protocol.BuildMTPReply(protocol.MTPReply{})), nil
				}
				conn := TunnelConn{opts: TunnelOptions{autoSize: s}, chunk: 16, lastCellOK: time.Now()}
				time.Sleep(tc.silence)
				if got := conn.confirmSmallerQuery(t.Context()); got != tc.shrink || !slices.Equal(probed, tc.wantProbe) {
					t.Fatalf("shrink=%d probes=%v, want %d %v", got, probed, tc.shrink, tc.wantProbe)
				}
				// Other workers failing in the same window share one probe.
				conn.confirmSmallerQuery(t.Context())
				if !slices.Equal(probed, tc.wantProbe) {
					t.Fatalf("repeated the size check immediately: %v", probed)
				}
			})
		})
	}
}
