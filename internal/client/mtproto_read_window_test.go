package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/miekg/dns"

	"github.com/sartoopjj/thefeed/internal/protocol"
)

func TestTunnelReadWindow(t *testing.T) {
	for _, windowed := range []bool{false, true} {
		name := "legacy"
		if windowed {
			name = "windowed"
		}
		t.Run(name, func(t *testing.T) {
			data := make([]byte, 7600)
			for i := range data {
				data[i] = byte(i % 251)
			}
			var indexed atomic.Int32
			var dropped atomic.Bool
			ex := func(ctx context.Context, plain []byte) ([]byte, error) {
				switch plain[0] {
				case protocol.MTPOpOpen:
					if !bytes.Equal(plain, []byte{protocol.MTPOpOpen, 1, 0x01}) {
						t.Errorf("unexpected OPEN: %x", plain)
					}
					r := protocol.BuildMTPOpenReply(protocol.MTPStatusOK, 16)
					if windowed {
						r = append(r, 0x01)
					}
					return r, nil
				case protocol.MTPOpClose:
					return []byte{protocol.MTPStatusOK}, nil
				}
				req, err := protocol.ParseMTPRequest(plain)
				if err != nil {
					return nil, err
				}
				start := int(req.DownAck)
				if req.Op == 6 {
					indexed.Add(1)
					start = int(plain[3])<<8 | int(plain[4])
					if start == 2*580 && dropped.CompareAndSwap(false, true) {
						return nil, context.DeadlineExceeded
					}
					if start%(2*580) != 0 {
						time.Sleep(2 * time.Millisecond)
					}
				}
				end := min(start+580, len(data))
				return protocol.BuildMTPReply(protocol.MTPReply{DownSeq: uint16(start), Down: data[start:end], DownLeft: uint16(len(data) - end)}), nil
			}
			c, err := DialTunnel(t.Context(), ex, 1, TunnelOptions{Window: 4, IdlePoll: time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			got := make([]byte, len(data))
			if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("download mismatch: %v", err)
			}
			if (indexed.Load() > 0) != windowed || (windowed && !dropped.Load()) {
				t.Fatalf("indexed polls %d, dropped %v", indexed.Load(), dropped.Load())
			}
		})
	}
}

func TestIndexedGapAcrossWrap(t *testing.T) {
	const size = protocol.MTPDownSlice
	c := &TunnelConn{inOff: 65000, downLeft: 4 * size, readWindow: true, opts: TunnelOptions{Window: 4}}
	c.cond = sync.NewCond(&c.mu)
	for _, i := range []int{3, 2, 0} {
		c.apply(&protocol.MTPReply{DownSeq: uint16(65000 + i*size), Down: bytes.Repeat([]byte{byte(i)}, size), DownLeft: uint16((3 - i) * size)}, 0)
	}
	if len(c.in) != size || len(c.ahead) != 2 {
		t.Fatal("did not preserve suffix across gap")
	}
	c.apply(&protocol.MTPReply{DownSeq: c.inOff, Down: bytes.Repeat([]byte{1}, size), DownLeft: 2 * size}, 0)
	if len(c.in) != 4*size || c.downLeft != 0 {
		t.Fatal("suffix lost")
	}
	for i, b := range c.in {
		if b != byte(i/size) {
			t.Fatal("bad order")
		}
	}
}

func TestReadWindowNegotiatedLimit(t *testing.T) {
	for _, tc := range []struct {
		flags        []byte
		window, want int
	}{
		{nil, 30, 1}, {[]byte{0}, 30, 1}, {[]byte{0xfe}, 30, 1}, {[]byte{0xff}, 30, 30},
		{[]byte{1}, 30, 30}, {[]byte{1}, 3, 3}, {[]byte{1}, 1000, protocol.MTPMaxReadWindow}, {[]byte{1}, 1, 1},
	} {
		ex := func(ctx context.Context, b []byte) ([]byte, error) {
			if b[0] == protocol.MTPOpOpen {
				return append(protocol.BuildMTPOpenReply(0, 16), tc.flags...), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		c, err := DialTunnel(t.Context(), ex, 2, TunnelOptions{Window: tc.window})
		if err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		c.downLeft = 32768
		got := min(c.opts.Window, c.readSpanLocked())
		c.mu.Unlock()
		c.CloseLocal()
		if got != tc.want {
			t.Errorf("%+v cells=%d", tc, got)
		}
	}
}

func TestIndexedPrefixDoesNotWaitForSlowTail(t *testing.T) {
	release := make(chan struct{})
	ex := func(ctx context.Context, b []byte) ([]byte, error) {
		switch b[0] {
		case protocol.MTPOpOpen:
			return append(protocol.BuildMTPOpenReply(0, 16), protocol.MTPReadWindowFlag), nil
		case protocol.MTPOpClose:
			return []byte{0}, nil
		}
		r, err := protocol.ParseMTPRequest(b)
		if err != nil {
			return nil, err
		}
		start := r.DownAck
		if r.Op == protocol.MTPOpRead {
			start = r.DownStart
		}
		if start >= 1160 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
			}
		}
		return protocol.BuildMTPReply(protocol.MTPReply{DownSeq: start, Down: make([]byte, 580), DownLeft: 1160}), nil
	}
	c, err := DialTunnel(t.Context(), ex, 2, TunnelOptions{Window: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseLocal()
	defer close(release)
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(c, make([]byte, 1160)); err != nil {
		t.Fatal(err)
	}
}

// Multiple wraps with a deterministic 10% loss schedule. The server sees
// only the cumulative ACK and the requested offset, never the missing data.
func TestWindowedStreamLossAcrossWraps(t *testing.T) {
	data := make([]byte, 150013)
	for i := range data {
		data[i] = byte(i % 251)
	}
	var mu sync.Mutex
	var base, requests, drops, maxAhead int
	ex := func(ctx context.Context, b []byte) ([]byte, error) {
		switch b[0] {
		case protocol.MTPOpOpen:
			return append(protocol.BuildMTPOpenReply(0, 16), protocol.MTPReadWindowFlag), nil
		case protocol.MTPOpClose:
			return []byte{0}, nil
		}
		r, err := protocol.ParseMTPRequest(b)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		requests++
		if requests%10 == 0 {
			drops++
			return nil, context.DeadlineExceeded
		}
		base += max(0, protocol.MTPSeqDelta(uint16(base), r.DownAck))
		start := base
		if r.Op == protocol.MTPOpRead {
			start += protocol.MTPSeqDelta(uint16(base), r.DownStart)
		}
		maxAhead = max(maxAhead, start-base)
		if start < base || start > len(data) {
			t.Errorf("offset %d at ACK %d", start, base)
			return nil, ErrTunnelLost
		}
		end := min(start+protocol.MTPDownSlice, len(data))
		return protocol.BuildMTPReply(protocol.MTPReply{DownSeq: uint16(start), Down: data[start:end], DownLeft: uint16(min(32768, len(data)-end))}), nil
	}
	c, err := DialTunnel(t.Context(), ex, 2, TunnelOptions{Window: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseLocal()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	got := make([]byte, len(data))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(data, got) {
		t.Fatal("stream mismatch", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if drops < 25 || maxAhead < 29*protocol.MTPDownSlice || maxAhead >= protocol.MTPMaxReadWindow*protocol.MTPDownSlice || requests > 305 {
		t.Fatal(requests, drops, maxAhead)
	}
}

// Hold the leading offset. The second answer must release a slot for a
// third request even though the cumulative acknowledgement cannot move.
func TestWindowRefillsBeforeHeadArrives(t *testing.T) {
	for _, up := range []bool{false, true} {
		t.Run(map[bool]string{false: "down", true: "up"}[up], func(t *testing.T) {
			third := make(chan struct{})
			var once sync.Once
			ex := func(ctx context.Context, b []byte) ([]byte, error) {
				if b[0] == protocol.MTPOpOpen {
					return append(protocol.BuildMTPOpenReply(0, 16), protocol.MTPReadWindowFlag), nil
				}
				req, err := protocol.ParseMTPRequest(b)
				if err != nil {
					return nil, err
				}
				if req.Op == protocol.MTPOpPoll {
					if up {
						return protocol.BuildMTPReply(protocol.MTPReply{}), nil
					}
					return protocol.BuildMTPReply(protocol.MTPReply{Down: make([]byte, 580), DownLeft: 1740}), nil
				}
				i := int(req.DownStart)/580 - 1
				if up {
					i = int(req.UpSeq) / 16
				}
				if i == 0 {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-third:
					}
				}
				if i == 2 {
					once.Do(func() { close(third) })
				}
				if up {
					return protocol.BuildMTPReply(protocol.MTPReply{}), nil
				}
				return protocol.BuildMTPReply(protocol.MTPReply{DownSeq: req.DownStart, Down: make([]byte, 580), DownLeft: uint16(580 * (2 - i))}), nil
			}
			c, err := DialTunnel(t.Context(), ex, 2, TunnelOptions{Window: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer c.CloseLocal()
			if up {
				go c.Write(abridgedFrame(make([]byte, 48)))
			}
			select {
			case <-third:
			case <-time.After(time.Second):
				t.Fatal("free slot blocked by first cell")
			}
		})
	}
}

func TestWritePreemptsLostIdlePoll(t *testing.T) {
	polling := make(chan struct{})
	var once sync.Once
	s := newFakeServer()
	ex := func(ctx context.Context, b []byte) ([]byte, error) {
		if b[0] == protocol.MTPOpPoll {
			once.Do(func() { close(polling) })
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return s.handle(b), nil
	}
	c, err := DialTunnel(t.Context(), ex, 2, TunnelOptions{Window: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseLocal()
	select {
	case <-polling:
	case <-time.After(time.Second):
		t.Fatal("no poll")
	}
	c.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := c.Write(abridgedFrame([]byte("test"))); err != nil {
		t.Fatal(err)
	}
}

func TestDNSCancelInterruptsRead(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	f, err := NewFetcher("example.test", "test", []string{pc.LocalAddr().String()})
	if err != nil {
		t.Fatal(err)
	}
	f.SetTimeout(15 * time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.queryResolver(ctx, pc.LocalAddr().String(), "prefix.example.test"); done <- err }()
	pc.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := pc.ReadFrom(make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case e := <-done:
		if !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel left UDP read blocked")
	}
}

func TestCumulativeACKStopsLostUpload(t *testing.T) {
	first := make(chan struct{})
	stopped := make(chan struct{})
	var calls atomic.Int32
	ex := func(ctx context.Context, b []byte) ([]byte, error) {
		if b[0] == protocol.MTPOpOpen {
			return protocol.BuildMTPOpenReply(0, 8), nil
		}
		r, err := protocol.ParseMTPRequest(b)
		if err != nil {
			return nil, err
		}
		if r.Op == protocol.MTPOpPoll {
			return protocol.BuildMTPReply(protocol.MTPReply{}), nil
		}
		if r.UpSeq == 0 {
			if calls.Add(1) == 1 {
				close(first)
			}
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		}
		select {
		case <-first:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return protocol.BuildMTPReply(protocol.MTPReply{UpAck: r.UpSeq + uint16(len(r.Chunk))}), nil
	}
	c, err := DialTunnel(t.Context(), ex, 2, TunnelOptions{Window: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseLocal()
	c.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := c.Write(abridgedFrame([]byte("abcdefgh"))); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("ACK did not cancel outstanding request")
	}
	if calls.Load() != 1 {
		t.Fatal("retried acknowledged data")
	}
}

// A burst with 30 slots, ten active resolvers, no early winner. Keep each
// simulated resolver blocked until every request has reached the transport.
func TestWindowUsesConfiguredScatterAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolvers := make([]string, 10)
		for i := range resolvers {
			resolvers[i] = fmt.Sprintf("127.0.0.%d", i+1)
		}
		f, err := NewFetcher("example.test", "test", resolvers)
		if err != nil {
			t.Fatal(err)
		}
		f.SetActiveResolvers(resolvers)
		f.SetScatter(10)
		f.SetRateLimit(30)
		f.SetTimeout(15 * time.Second)
		info := &protocol.MTPInfo{Enabled: true, Domains: []string{"m.example.test"}, EkPub: make([]byte, 32), MinVersion: protocol.MTProtoVersion, MaxVersion: protocol.MTProtoVersion}
		s, err := NewMTProtoSessionOn(f, info, protocol.ChatCellPlainSize)
		if err != nil {
			t.Fatal(err)
		}
		s.live = true
		var count atomic.Int32
		gate := make(chan struct{})
		f.exchangeFn = func(ctx context.Context, m *dns.Msg, addr string) (*dns.Msg, time.Duration, error) {
			deadline, ok := ctx.Deadline()
			if !ok || time.Until(deadline) != 15*time.Second {
				t.Errorf("DNS timeout %v", time.Until(deadline))
			}
			if count.Add(1) == 300 {
				close(gate)
			}
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
			<-ctx.Done()
			return nil, 0, ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var wg sync.WaitGroup
		for range s.InFlight() {
			wg.Go(func() { _, _ = s.Exchange(ctx, protocol.BuildMTPPoll(0)) })
		}
		select {
		case <-gate:
		case <-time.After(time.Second):
			t.Fatalf("started %d/300", count.Load())
		}
		cancel()
		wg.Wait()
	})
}

func TestTransportRetryKeepsNameUntilBadReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		info := &protocol.MTPInfo{Enabled: true, Domains: []string{"m.example.test"}, EkPub: make([]byte, 32), MinVersion: protocol.MTProtoVersion, MaxVersion: protocol.MTProtoVersion}
		var names []string
		var key [protocol.KeySize]byte
		var ref [protocol.ChatSelectorSize]byte
		s, err := NewMTProtoSession(func(ctx context.Context, name string) ([]byte, error) {
			names = append(names, name)
			switch len(names) {
			case 1:
				return nil, context.DeadlineExceeded
			case 2:
				return []byte("unopenable"), nil
			default:
				return protocol.SealChatResponse(key, ref, 1, 0, protocol.BuildMTPReply(protocol.MTPReply{})), nil
			}
		}, key, protocol.QuerySingleLabel, info, protocol.ChatCellPlainSize)
		if err != nil {
			t.Fatal(err)
		}
		s.live = true
		c := TunnelConn{ex: s.Exchange}
		if _, err := c.exchangeCell(t.Context(), cell{plain: protocol.BuildMTPPoll(0)}); err != nil {
			t.Fatal(err)
		}
		if len(names) != 3 || names[0] != names[1] || names[1] == names[2] {
			t.Fatal("incorrect query reuse")
		}
	})
}
