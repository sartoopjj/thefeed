package server

import (
	"bytes"
	"testing"
	"time"

	"github.com/sartoopjj/thefeed/internal/protocol"
)

func TestMTProtoReadWindowRelay(t *testing.T) {
	dc := newFakeDC(t)
	r := newTestRelay(t, dc, func(c *MTProtoConfig) { c.DownBytesPerMin = 1400 })
	c := newTestClient(t, r)
	open := c.op(append(protocol.BuildMTPOpen(2), protocol.MTPReadWindowFlag))
	if len(open) != 3 || open[2] != protocol.MTPReadWindowFlag {
		t.Fatalf("no window negotiation: %v", open)
	}
	c.data(0, 0, []byte("go"))
	data := make([]byte, 2000)
	for i := range data {
		data[i] = byte(i % 251)
	}
	dc.push(t, data)
	tun := r.sessions[c.ref].currentTunnel()
	deadline := time.Now().Add(time.Second)
	for {
		tun.mu.Lock()
		ready := len(tun.down) >= len(data)
		tun.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("downstream data did not arrive")
		}
		time.Sleep(time.Millisecond)
	}
	read := func(ack, start uint16) *protocol.MTPReply {
		got, err := protocol.ParseMTPReply(c.op(protocol.BuildMTPRead(ack, start)))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, start := range []int{1160, 580, 0, 580} {
		got := read(0, uint16(start))
		if int(got.DownSeq) != start || !bytes.Equal(got.Down, data[start:min(start+580, 1400)]) {
			t.Fatalf("slice %d returned sequence %d, length %d", start, got.DownSeq, len(got.Down))
		}
	}
	if got := read(0, 1740); len(got.Down) != 0 {
		t.Fatal("rate cap was bypassed")
	}
	if got := read(580, 580); !bytes.Equal(got.Down, data[580:1160]) {
		t.Fatal("acknowledging the prefix changed a later slice")
	}
	if got := read(580, 0); len(got.Down) != 0 {
		t.Fatal("old offset replayed acknowledged bytes")
	}
	if got := c.poll(1400); len(got.Down) != 0 {
		t.Fatal("rate cap charged the wrong amount")
	}
}

// A cancelled poll may reach the relay for the first time after the
// 16-bit stream offset wraps. Its old ACK cannot release new bytes.
func TestDelayedPollAcrossWrap(t *testing.T) {
	r := newTestRelay(t, newFakeDC(t), nil)
	c := newTestClient(t, r)
	c.mustOpen()
	old, p := c.sealed(protocol.BuildMTPPoll(0))
	tun := r.sessions[c.ref].currentTunnel()
	tun.mu.Lock()
	tun.downOff = 64000
	tun.down = make([]byte, 3000)
	tun.mu.Unlock()
	c.poll(65000)
	c.deliver(old, p)
	tun.mu.Lock()
	defer tun.mu.Unlock()
	if tun.downOff != 65000 || len(tun.down) != 2000 {
		t.Fatal("late ACK consumed unread bytes", tun.downOff, len(tun.down))
	}
}

func TestMTProtoOpenFlags(t *testing.T) {
	r := newTestRelay(t, newFakeDC(t), nil)
	c := newTestClient(t, r)
	for _, flags := range [][]byte{nil, {0}, {0x02}, {0xfe}, {0x01}, {0x03}, {0xff}, nil} {
		got := c.op(append(protocol.BuildMTPOpen(2), flags...))
		want := protocol.BuildMTPOpenReply(protocol.MTPStatusOK, byte(protocol.MTPChunkSize(protocol.ChatCellPlainMax)))
		if len(flags) > 0 && flags[0]&1 != 0 {
			want = append(want, 1)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("flags %x: got %x want %x", flags, got, want)
		}
	}
}
