package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tgerr"
	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

const telUploadMaxBytes = 1 << 20

// Bound the time without a confirmed part so slow, steadily advancing
// uploads can still finish.
const telUploadIdleTimeout = 15 * time.Minute

func uploadIdleContext(parent context.Context, idle time.Duration) (context.Context, func(int64), func()) {
	ctx, cancel := context.WithCancelCause(parent)
	var mu sync.Mutex
	deadline := time.Now().Add(idle)
	var timer *time.Timer
	mu.Lock()
	timer = time.AfterFunc(idle, func() {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		// An acknowledgement may have moved the deadline while this callback
		// was waiting for the lock.
		if left := time.Until(deadline); left > 0 {
			timer.Reset(left)
			return
		}
		cancel(context.DeadlineExceeded)
	})
	mu.Unlock()
	var confirmed int64
	advance := func(n int64) {
		mu.Lock()
		defer mu.Unlock()
		if n <= confirmed || ctx.Err() != nil {
			return
		}
		confirmed = n
		deadline = time.Now().Add(idle)
		timer.Reset(idle)
	}
	return ctx, advance, func() {
		mu.Lock()
		defer mu.Unlock()
		cancel(nil)
		timer.Stop()
	}
}

var telUploadSlots = make(chan struct{}, 2)

type telUploadMeta struct {
	Peer     tgbridge.Peer
	Caption  string
	ReplyTo  int
	RandomID int64 `json:"randomId,string"`
}

type telUploadSend func(context.Context, tgbridge.Peer, string, string, string, []byte, int64, int, tgbridge.UploadProgress) (tgbridge.Sent, error)

func (s *Server) handleTelUpload(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	wipes := h.wipes.Load()
	h.serveUpload(w, r, func(ctx context.Context, peer tgbridge.Peer, name, mimeType, caption string, data []byte, id int64, replyTo int, progress tgbridge.UploadProgress) (sent tgbridge.Sent, err error) {
		h.beginTransfer()
		defer h.endTransfer()
		if h.wipes.Load() != wipes {
			return sent, errTelAccountGone
		}
		if err = h.connectForTransfer(ctx); err != nil {
			if errors.Is(err, errAttachmentNeedsRelay) {
				err = tgbridge.ErrNotConnected
			}
			return
		}
		err = h.withBridge(ctx, func(b *tgbridge.Bridge) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if h.wipes.Load() != wipes {
				return errTelAccountGone
			}
			sent, err = b.SendFile(ctx, peer, name, mimeType, caption, data, id, replyTo, progress)
			return err
		})
		return
	})
}

func (h *telHub) serveUpload(w http.ResponseWriter, r *http.Request, send telUploadSend) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	select {
	case telUploadSlots <- struct{}{}:
		defer func() { <-telUploadSlots }()
	default:
		http.Error(w, "upload busy", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, telUploadMaxBytes+32*1024)
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "invalid upload", http.StatusBadRequest)
		return
	}
	meta, err := reader.NextPart()
	if err != nil || meta.FormName() != "meta" {
		http.Error(w, "invalid upload metadata", http.StatusBadRequest)
		return
	}
	const maxMeta = 16 * 1024
	raw, err := io.ReadAll(io.LimitReader(meta, maxMeta+1))
	var req telUploadMeta
	if err != nil || len(raw) > maxMeta || json.Unmarshal(raw, &req) != nil ||
		req.Peer.ID <= 0 || !isTelUploadPeer(req.Peer.Kind) || req.Peer.ReadOnly || req.RandomID == 0 ||
		req.ReplyTo < 0 || req.ReplyTo > 1<<31-1 || utf8.RuneCountInString(req.Caption) > 1024 {
		http.Error(w, "invalid upload metadata", http.StatusBadRequest)
		return
	}

	file, err := reader.NextPart()
	if err != nil || file.FormName() != "file" || file.FileName() == "" || len(file.FileName()) > 255 {
		http.Error(w, "invalid upload file", http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(io.LimitReader(file, telUploadMaxBytes+1))
	var limit *http.MaxBytesError
	if len(data) > telUploadMaxBytes || errors.As(err, &limit) {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil || len(data) == 0 {
		http.Error(w, "invalid upload file", http.StatusBadRequest)
		return
	}
	if _, err := reader.NextPart(); err != io.EOF {
		http.Error(w, "invalid upload file", http.StatusBadRequest)
		return
	}

	ctx, advance, stop := uploadIdleContext(r.Context(), telUploadIdleTimeout)
	defer stop()
	mimeType := http.DetectContentType(data)
	stream := r.Header.Get("Accept") == "application/x-ndjson"
	var encoder *json.Encoder
	var finalizing bool
	if stream {
		w.Header().Set("Content-Type", "application/x-ndjson")
		encoder = json.NewEncoder(w)
		ctx = tgbridge.WithUploadWireProgress(ctx, func(n int64) {
			if encoder.Encode(map[string]any{"relayed": n}) == nil {
				_ = http.NewResponseController(w).Flush()
			}
		})
	}
	progress := func(n int64) error {
		advance(n)
		finalizing = finalizing || n == int64(len(data))
		if encoder == nil {
			return nil
		}
		if err := encoder.Encode(map[string]any{"uploaded": n}); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	sent, err := send(ctx, req.Peer, file.FileName(), mimeType, req.Caption, data, req.RandomID, req.ReplyTo, progress)
	if err != nil {
		if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		h.noteYouBlocked(req.Peer, err)
		if stream {
			var bridgeFailure *bridgeErr
			if ctx.Err() == nil && errors.As(err, &bridgeFailure) {
				h.dropDeadBridge(err)
			}
			if finalizing && (isLostReply(err) || isDeadConnection(err) ||
				errors.Is(err, io.ErrUnexpectedEOF) || tgerr.Is(err, "RANDOM_ID_DUPLICATE")) {
				_ = encoder.Encode(map[string]any{"ok": false, "unconfirmed": true})
			} else {
				_ = encoder.Encode(map[string]any{"ok": false, "reason": h.statusKey(err)})
			}
		} else {
			telFail(w, h, err)
		}
		return
	}
	h.noteDelivered(req.Peer)
	result := map[string]any{"ok": true, "msgId": sent.ID, "date": sent.Date}
	if stream {
		_ = encoder.Encode(result)
	} else {
		writeJSON(w, result)
	}
}

func isTelUploadPeer(kind tgbridge.PeerKind) bool {
	switch kind {
	case tgbridge.PeerUser, tgbridge.PeerBot, tgbridge.PeerGroup, tgbridge.PeerForum, tgbridge.PeerChannel:
		return true
	}
	return false
}
