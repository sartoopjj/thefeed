package web

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func (s *Server) handleTelAttachment(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	h.serveAttachment(w, r, h.downloadAttachment, h.downloadAttachmentFrom)
}

type telAttachmentDownload func(context.Context, tgbridge.Peer, int, func(*tgbridge.Attachment) (io.Writer, error)) error

func (h *telHub) downloadAttachment(ctx context.Context, p tgbridge.Peer, id int, begin func(*tgbridge.Attachment) (io.Writer, error)) error {
	h.beginTransfer()
	defer h.endTransfer()
	return h.withBridgeOnce(ctx, func(b *tgbridge.Bridge) error { return b.DownloadAttachment(ctx, p, id, begin) })
}

func (h *telHub) serveAttachment(w http.ResponseWriter, r *http.Request, download telAttachmentDownload, downloadFrom telAttachmentDownloadFrom) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Peer                           tgbridge.Peer
		MsgID                          int
		PhotoQuality                   string
		RestorePhoto                   bool
		MediaID                        int64 `json:"mediaId,string"`
		SlideID                        int64 `json:"slideId,string"`
		CachedOnly                     bool
		Background, StatusOnly, Cancel bool
	}
	if err := h.s.telDecode(r, &req); err != nil || req.Peer.ID <= 0 || req.MsgID <= 0 || !tgbridge.ValidPhotoQuality(req.PhotoQuality) {
		http.Error(w, "bad request", 400)
		return
	}
	variant := telAttachmentVariant{quality: req.PhotoQuality, slide: req.SlideID}
	if !req.CachedOnly && (req.Background || req.StatusOnly || req.Cancel) {
		restore := req.StatusOnly && req.RestorePhoto && req.MediaID > 0 && !req.Cancel && !req.Background
		var explicit bool
		if restore {
			variant.quality, explicit = h.store().restorePhotoQuality(req.Peer, req.MsgID, req.MediaID, req.PhotoQuality, req.SlideID)
		}
		status, err := h.attachmentJobRequest(req.Peer, req.MsgID, req.Background && !req.StatusOnly, req.Cancel, downloadFrom, variant)
		if err != nil {
			code := http.StatusServiceUnavailable
			if errors.Is(err, tgbridge.ErrAttachmentUnavailable) {
				code = http.StatusForbidden
			}
			http.Error(w, err.Error(), code)
			return
		}
		if restore {
			status.PhotoQuality = &variant.quality
			status.ExplicitPhotoQuality = explicit
		}
		writeJSON(w, status)
		return
	}
	cache := h.store()
	pending, hit, lookupErr := cache.attachmentRequest(req.Peer, req.MsgID, req.CachedOnly, variant)
	if hit != nil {
		serveCachedTelAttachment(w, r, hit)
		return
	}
	if req.CachedOnly {
		http.Error(w, "attachment not cached", http.StatusNotFound)
		return
	}
	if errors.Is(lookupErr, errAttachmentPending) {
		http.Error(w, lookupErr.Error(), http.StatusConflict)
		return
	}
	if lookupErr != nil {
		http.Error(w, "attachment unavailable", http.StatusForbidden)
		return
	}
	var stage *attachmentWrite
	complete := false
	defer func() { cache.finishAttachment(pending, stage, complete) }()
	started := false
	ctx := tgbridge.WithAttachmentSlide(tgbridge.WithPhotoQuality(r.Context(), variant.quality), variant.slide)
	err := download(ctx, req.Peer, req.MsgID, func(a *tgbridge.Attachment) (io.Writer, error) {
		out := beginTelAttachment(w, a)
		started = true
		if pending != nil {
			stage = cache.stageAttachment(pending, a)
			if stage != nil {
				out = io.MultiWriter(out, stage)
			}
		}
		return out, nil
	})
	complete = err == nil
	if err == nil {
		return
	}
	if started {
		// A short binary response must fail, even after headers have gone out.
		panic(http.ErrAbortHandler)
	}
	if errors.Is(err, tgbridge.ErrAttachmentUnavailable) {
		http.Error(w, "attachment unavailable", 403)
		return
	}
	http.Error(w, "Telegram download failed", http.StatusBadGateway)
}

func beginTelAttachment(w http.ResponseWriter, a *tgbridge.Attachment) io.Writer {
	return beginTelAttachmentResponse(w, a, a.Size, http.StatusOK)
}

func beginTelAttachmentResponse(w http.ResponseWriter, a *tgbridge.Attachment, length int64, status int) io.Writer {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Attachment-Mime", a.MIME)
	if a.MediaID != 0 {
		w.Header().Set("X-Attachment-Media-Id", strconv.FormatInt(a.MediaID, 10))
	}
	w.Header().Set("X-Attachment-Name", url.PathEscape(a.Name))
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)
	out := &flushAfterEachWriter{w: w, flusher: flusher}
	out.Flush()
	return out
}
