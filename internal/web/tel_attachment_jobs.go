package web

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

type telAttachmentStatus struct {
	PhotoQuality         *string `json:"photoQuality,omitempty"`
	ExplicitPhotoQuality bool    `json:"explicitPhotoQuality,omitempty"`
	State                string  `json:"state"`
	Stage                string  `json:"stage,omitempty"`
	Received             int64   `json:"received"`
	Total                int64   `json:"total"`
}

type telAttachmentJob struct {
	cancel   context.CancelFunc
	done     chan struct{}
	stage    atomic.Value              // string, written by the download worker
	stopping bool                      // guarded by attachmentMu
	restart  telAttachmentDownloadFrom // one requested successor, guarded by attachmentMu
}

type telAttachmentDownloadFrom func(context.Context, tgbridge.Peer, int, func(*tgbridge.Attachment) (io.Writer, int64, error)) error

func (h *telHub) downloadAttachmentFrom(ctx context.Context, p tgbridge.Peer, id int, begin func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
	h.beginTransfer()
	defer h.endTransfer()
	if err := h.connectForTransfer(ctx); err != nil {
		return err
	}
	return h.withBridge(ctx, func(b *tgbridge.Bridge) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return b.DownloadAttachmentFrom(ctx, p, id, begin)
	})
}

func (h *telHub) cancelAttachmentJobsLocked() {
	for _, j := range h.attachmentJobs {
		j.restart = nil
		j.cancel()
	}
}

func (s *Server) drainAttachmentJobs() {
	s.telAccountsMu.Lock()
	hubs := []*telHub{s.tel}
	for _, h := range s.telHubs {
		hubs = append(hubs, h)
	}
	s.telAccountsMu.Unlock()
	for _, h := range hubs {
		if h == nil {
			continue
		}
		h.attachmentMu.Lock()
		h.cancelAttachmentJobsLocked()
		var waiting []chan struct{}
		for _, j := range h.attachmentJobs {
			waiting = append(waiting, j.done)
		}
		h.attachmentMu.Unlock()
		for _, done := range waiting {
			<-done
		}
	}
}

var errAttachmentNeedsRelay = errors.New("Telegram attachment requires a connected relay")

func (h *telHub) attachmentRelay() (Config, string) {
	h.mu.Lock()
	cfg, nick := h.lastCfg, h.lastNick
	h.mu.Unlock()
	if cfg.Domain == "" {
		cfg, nick, _ = h.s.configForServerKey(h.resumeServer())
	}
	return cfg, nick
}

func (h *telHub) connectForTransfer(ctx context.Context) error {
	h.mu.Lock()
	bridge, connecting, gen := h.bridge, h.connecting, h.connGen
	h.mu.Unlock()
	if bridge != nil {
		return nil
	}
	if connecting {
		return h.waitForTransferConnection(ctx, gen)
	}
	cfg, nick := h.attachmentRelay()
	if cfg.Domain == "" {
		return errAttachmentNeedsRelay
	}
	if raw, err := h.sessionFile().LoadSession(ctx); err != nil || len(raw) == 0 {
		return errAttachmentNeedsRelay
	}
	h.mu.Lock()
	if h.connGen != gen || ctx.Err() != nil {
		h.mu.Unlock()
		return context.Canceled
	}
	if h.bridge != nil {
		h.mu.Unlock()
		return nil
	}
	if h.connecting {
		h.mu.Unlock()
		return h.waitForTransferConnection(ctx, gen)
	}
	h.connecting, h.connectingKey = true, chatServerKey(cfg.Domain)
	wait := &telConnectWait{done: make(chan struct{})}
	h.connectWait = wait
	base := h.ctx
	if base == nil {
		base = context.Background()
	}
	connectCtx, cancel := context.WithTimeout(base, telConnectTimeout)
	h.connectCancel = cancel
	h.mu.Unlock()
	h.telSafeGo("transfer connect", func() {
		err := tgbridge.ErrNotConnected
		defer func() { h.connectDone(gen, err) }()
		defer cancel()
		err = h.connect(connectCtx, cfg, nick, gen)
	})
	return h.awaitTransferConnection(ctx, gen, wait)
}

func (h *telHub) waitForTransferConnection(ctx context.Context, gen uint64) error {
	h.mu.Lock()
	if h.connGen != gen || ctx.Err() != nil {
		h.mu.Unlock()
		return context.Canceled
	}
	if h.bridge != nil {
		h.mu.Unlock()
		return nil
	}
	if !h.connecting {
		h.mu.Unlock()
		return tgbridge.ErrNotConnected
	}
	if h.connectWait == nil {
		h.connectWait = &telConnectWait{done: make(chan struct{})}
	}
	wait := h.connectWait
	h.mu.Unlock()
	return h.awaitTransferConnection(ctx, gen, wait)
}

func (h *telHub) awaitTransferConnection(ctx context.Context, gen uint64, wait *telConnectWait) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wait.done:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connGen != gen {
		return context.Canceled
	}
	if wait.err != nil {
		return wait.err
	}
	if h.bridge == nil {
		return tgbridge.ErrNotConnected
	}
	return ctx.Err()
}

func (h *telHub) attachmentJobRequest(p tgbridge.Peer, id int, start, cancel bool, download telAttachmentDownloadFrom, variants ...telAttachmentVariant) (telAttachmentStatus, error) {
	h.attachmentMu.Lock()
	defer h.attachmentMu.Unlock()
	c := h.store()
	key := newTelAttachmentEntry(p, id, variants).indexKey()
	j := h.attachmentJobs[key]
	if cancel && j != nil {
		j.restart = nil
		j.stopping = true
		j.cancel()
		h.attachmentMu.Unlock()
		// An RPC may still be unwinding on a slow link. Acknowledge the
		// cancellation promptly while preserving the single writer per file.
		select {
		case <-j.done:
		case <-time.After(150 * time.Millisecond):
		}
		h.attachmentMu.Lock()
		j = h.attachmentJobs[key]
	}
	received, total, ready := c.attachmentProgress(p, id, variants...)
	s := telAttachmentStatus{State: "idle", Received: received, Total: total}
	if ready {
		s.State = "ready"
		return s, nil
	}
	if j != nil {
		select {
		case <-j.done:
			s.State = "paused"
		default:
			if j.stopping {
				s.State = "paused"
				if start && !cancel {
					j.restart = download
				}
				if j.restart != nil {
					s.State, s.Stage = "loading", "queued"
				}
				return s, nil
			}
			s.State = "loading"
			s.Stage, _ = j.stage.Load().(string)
			if s.Stage == "retrying" {
				s.State = "retrying"
			}
			return s, nil
		}
	} else if total > 0 {
		s.State = "paused"
	}
	if !start || cancel {
		return s, nil
	}

	return h.startAttachmentLocked(c, key, p, id, download, s, variants...)
}

// Only start a successor after the previous writer closed its checkpoint.
func (h *telHub) startAttachmentLocked(c *telCache, key string, p tgbridge.Peer, id int, download telAttachmentDownloadFrom, s telAttachmentStatus, variants ...telAttachmentVariant) (telAttachmentStatus, error) {
	entry, hit, err := c.attachmentRequest(p, id, false, variants...)
	if hit != nil {
		hit.Close()
		s.State = "ready"
		s.Received = hit.info.Size
		s.Total = hit.info.Size
		return s, nil
	}
	if errors.Is(err, errAttachmentPending) {
		s.State = "loading"
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if entry == nil {
		return s, errors.New("attachment cache unavailable")
	}
	h.mu.Lock()
	base := h.ctx
	h.mu.Unlock()
	if base == nil {
		base = context.Background()
	}
	ctx, stop := context.WithCancel(base)
	if !c.bindAttachmentCancel(entry, stop) {
		stop()
		c.finishAttachment(entry, nil, false)
		return s, tgbridge.ErrAttachmentUnavailable
	}
	j := &telAttachmentJob{cancel: stop, done: make(chan struct{})}
	j.stage.Store("queued")
	s.Stage = "queued"
	if h.attachmentJobs == nil {
		h.attachmentJobs = make(map[string]*telAttachmentJob)
	}
	h.attachmentJobs[key] = j
	h.telSafeGo("attachment", func() {
		// Release active entries once published. Keep a paused marker for a
		// stopped request that hadn't received any metadata yet.
		defer func() {
			stop()
			h.attachmentMu.Lock()
			close(j.done)
			defer h.attachmentMu.Unlock()
			if h.attachmentJobs[key] == j {
				if j.restart != nil && base.Err() == nil {
					_, err := h.startAttachmentLocked(c, key, p, id, j.restart, telAttachmentStatus{}, variants...)
					if err == nil && h.attachmentJobs[key] != j {
						return
					}
				}
				if _, total, ready := c.attachmentProgress(p, id, variants...); ready || total > 0 {
					delete(h.attachmentJobs, key)
				}
			}
		}()
		h.s.attachmentSlotsOnce.Do(func() { h.s.attachmentSlots = make(chan struct{}, 2) })
		downloadCtx := tgbridge.WithAttachmentSlide(tgbridge.WithPhotoQuality(ctx, entry.PhotoQuality), entry.SlideID)
		j.run(downloadCtx, c, entry, p, id, download, h.s.attachmentSlots)
	})
	s.State = "loading"
	return s, nil
}

func (j *telAttachmentJob) run(ctx context.Context, c *telCache, e *telAttachmentEntry, p tgbridge.Peer, id int, download telAttachmentDownloadFrom, slots chan struct{}) {
	var stage *attachmentWrite
	complete := false
	defer func() { c.finishAttachment(e, stage, complete) }()
	checkpoint := func() error {
		err := c.checkpointAttachment(e, stage)
		stage = nil
		return err
	}
	begin := func(a *tgbridge.Attachment) (io.Writer, int64, error) {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		// withBridge may resolve the file again after reconnecting in one call.
		if stage != nil {
			if err := checkpoint(); err != nil {
				return nil, 0, err
			}
		}
		w, offset, err := c.resumeAttachment(e, a)
		if err != nil {
			return nil, 0, err
		}
		stage = w
		j.stage.Store("receiving")
		return w, offset, nil
	}
	var backoff attachmentBackoff
	for ctx.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		before, _, _ := c.attachmentProgress(p, id, e.variant())
		err := func() error {
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			j.stage.Store("preparing")
			return attachmentAttempt(ctx, p, id, begin, download)
		}()
		if ctx.Err() != nil || errors.Is(err, errTelAccountGone) {
			return
		}
		if errors.Is(err, tgbridge.ErrAttachmentUnavailable) {
			c.discardAttachmentPartial(e)
			return
		}
		if err == nil {
			complete = true
			return
		}
		if errors.Is(err, errAttachmentStorage) || isUnregisteredKey(err) {
			return
		}
		if err := checkpoint(); err != nil {
			return
		}
		after, _, _ := c.attachmentProgress(p, id, e.variant())
		wait := backoff.next(err, after > before)
		if wait == 0 {
			return
		}
		j.stage.Store("retrying")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

	}
}

// A lost RPC must release its slot. Bound inactivity, not the lifetime of a
// large file. The next attempt revalidates the file and resumes its checkpoint.
type attachmentProgressWriter struct {
	io.Writer
	timer *time.Timer
}

func (w attachmentProgressWriter) Write(b []byte) (int, error) {
	n, err := w.Writer.Write(b)
	if n > 0 {
		w.timer.Reset(telCallTimeout)
	}
	return n, err
}

func attachmentAttempt(ctx context.Context, p tgbridge.Peer, id int, begin func(*tgbridge.Attachment) (io.Writer, int64, error), download telAttachmentDownloadFrom) error {
	attempt, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(telCallTimeout, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	err := download(attempt, p, id, func(a *tgbridge.Attachment) (io.Writer, int64, error) {
		if err := attempt.Err(); err != nil {
			return nil, 0, err
		}
		w, off, err := begin(a)
		if err != nil {
			return nil, 0, err
		}
		timer.Reset(telCallTimeout)
		return attachmentProgressWriter{w, timer}, off, nil
	})
	if errors.Is(err, context.Canceled) && context.Cause(attempt) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return err
}

type attachmentBackoff struct {
	delay           time.Duration
	unknownFailures int
}

func (b *attachmentBackoff) next(err error, progress bool) time.Duration {
	if progress || b.delay == 0 {
		b.delay = time.Second
		b.unknownFailures = 0
	}
	wait, known := attachmentRetryDelay(err, b.delay)
	if !known {
		b.unknownFailures++
		if b.unknownFailures >= 3 {
			return 0
		}
	}
	b.delay = min(2*b.delay, time.Minute)
	return wait
}

// Unknown failures receive a bounded retry budget. Transport outages can
// outlast the browser session, while Telegram flood waits set their own floor.
func attachmentRetryDelay(err error, delay time.Duration) (time.Duration, bool) {
	if errors.Is(err, errAttachmentNeedsRelay) {
		return 0, true
	}
	if flood, ok := tgerr.AsFloodWait(err); ok {
		return max(flood, delay), true
	}
	if rpc, ok := tgerr.As(err); ok {
		if rpc.Code >= 500 || rpc.IsType("FILE_REFERENCE_EXPIRED") || rpc.IsType("FILE_REFERENCE_INVALID") {
			return delay, true
		}
		return 0, true
	}
	var netErr net.Error
	transient := isDeadConnection(err) || isLostReply(err) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
	return delay, transient
}
