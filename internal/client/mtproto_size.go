package client

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/sartoopjj/thefeed/internal/protocol"
)

// MTProtoAuto uses the existing HELLO fragments to test the path. There is
// no new wire field. Each size change during HELLO gets fresh keys and tag.
const MTProtoAuto = -1
const mtpCompact = 8
const mtpSizeCheckAfter = 30 * time.Second

type mtpSizeChange struct{ size int }

func (*mtpSizeChange) Error() string { return "mtproto: retry at smaller query size" }

func (c *TunnelConn) confirmSmallerQuery(ctx context.Context) int {
	s := c.opts.autoSize
	if s == nil || ctx.Err() != nil {
		return 0
	}
	c.mu.Lock()
	now := time.Now()
	if c.chunk <= protocol.MTPChunkSize(mtpCompact) ||
		now.Sub(c.lastCellOK) < mtpSizeCheckAfter || now.Before(c.nextSizeCheck) {
		c.mu.Unlock()
		return 0
	}
	c.nextSizeCheck = now.Add(mtpSizeCheckAfter)
	size, ack := c.chunk+protocol.MTPDataHeader, c.inOff
	c.mu.Unlock()

	smaller := protocol.ChatCellPlainSize
	if size <= smaller {
		smaller = mtpCompact
	}
	poll := protocol.BuildMTPPoll(ack)
	// A loss burst can affect every query size. Compare two polls before
	// switching, and keep regular stream retries running in either case.
	for {
		small, err := s.exchange(ctx, poll, smaller)
		if err == nil {
			if reply, err := protocol.ParseMTPReply(small); err == nil && reply.Status == protocol.MTPStatusOK {
				break
			}
			return 0
		}
		var loss *cellTransportError
		if smaller == mtpCompact || ctx.Err() != nil || !errors.As(err, &loss) {
			return 0
		}
		smaller = mtpCompact
	}
	_, err := s.exchange(ctx, poll, size)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.lastCellOK = time.Now()
		return 0
	}
	var loss *cellTransportError
	if ctx.Err() == nil && errors.As(err, &loss) && time.Since(c.lastCellOK) >= mtpSizeCheckAfter {
		return smaller
	}
	return 0
}

// RefreshTunnelPath is called by the existing keepalive loop. Reordering
// the same healthy resolvers does not invalidate a learned size.
func (f *Fetcher) RefreshTunnelPath(resolvers []string, networkChanged bool) {
	if len(resolvers) > 0 {
		old, next := f.Resolvers(), slices.Clone(resolvers)
		slices.Sort(old)
		slices.Sort(next)
		if !slices.Equal(old, next) {
			f.SetActiveResolvers(resolvers)
			networkChanged = true
		}
	}
	if networkChanged {
		f.tunnelPath.Add(1)
	}
}

var probeDelays = [...]time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// Called with mu held. A successful step up or down starts a new ladder.
func (s *MTProtoSession) resetProbeLocked() {
	s.probeStep = 0
	s.probeAfter = time.Now().Add(probeDelays[0])
}

func (s *MTProtoSession) shrink() bool {
	return s.shrinkTo(0)
}

func (s *MTProtoSession) shrinkTo(size int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.auto || s.budget <= mtpCompact {
		return false
	}
	if size == 0 {
		size = mtpCompact
		if s.budget > protocol.ChatCellPlainSize {
			size = protocol.ChatCellPlainSize
		}
	}
	if size >= s.budget {
		return false
	}
	s.budget = size
	s.resetProbeLocked()
	return true
}

// Probe with an ordinary poll, never an extra DATA operation. Only an
// authenticated response can increase the budget for a future window.
func (s *MTProtoSession) probeLocked(op byte) int {
	if !s.auto || op != protocol.MTPOpPoll || s.budget >= protocol.ChatCellPlainMax {
		return 0
	}
	if s.pathVersion != nil {
		if v := s.pathVersion(); v != s.lastPath {
			s.lastPath = v
			s.probeStep = 0
			s.probeAfter = time.Time{}
		}
	}
	now := time.Now()
	if now.Before(s.probeAfter) {
		return 0
	}
	// Reserve the next slot before releasing mu. A valid reply resets it.
	s.probeStep = min(s.probeStep+1, len(probeDelays)-1)
	s.probeAfter = now.Add(probeDelays[s.probeStep])
	if s.budget == mtpCompact {
		return protocol.ChatCellPlainSize
	}
	return protocol.ChatCellPlainMax
}

// DialTunnel respects both relay limits (HELLO and OPEN) and the local
// choice. Only Auto changes sizes during the lifetime of a stream.
func (s *MTProtoSession) DialTunnel(ctx context.Context, dc int, opts TunnelOptions) (*TunnelConn, error) {
	if s.Chunk() < protocol.MTPMinChunk {
		return nil, ErrMTProtoSessionLost
	}
	if s.auto {
		opts.autoSize = s
		s.mu.Lock()
		maxChunk := int(s.chunk)
		s.mu.Unlock()
		if opts.Chunk == 0 || opts.Chunk > maxChunk {
			opts.Chunk = maxChunk
		}
	} else if n := s.Chunk(); opts.Chunk == 0 || opts.Chunk > n {
		opts.Chunk = n
	}
	return DialTunnel(ctx, s.Exchange, dc, opts)
}

// A lost answer does not imply a lost request. The relay may already hold
// later ranges, keyed by their original start offset. Do not send smaller
// speculative cells into those ranges: repair one prefix at a time, never
// crossing an old boundary. A cumulative ACK can skip whole buffered ranges.
// Called only by the pump. The old workers are joined before it runs again.
func (c *TunnelConn) resizeWindow(sentEnd uint16, upload bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if upload && len(c.repair) == 0 {
		left := protocol.MTPSeqDelta(c.outOff, sentEnd)
		for n := 0; n < left; {
			n += min(c.chunk, left-n)
			c.repair = append(c.repair, c.outOff+uint16(n))
		}
	}
	c.chunk = min(c.maxChunk, c.opts.autoSize.Chunk())
}
