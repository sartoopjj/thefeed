package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

var attachmentPeer = tgbridge.Peer{Kind: tgbridge.PeerChannel, ID: 7}

const attachmentText = "private attachment bytes"

func attachmentRequestBody(p tgbridge.Peer, id int, local bool) io.Reader {
	peer, _ := json.Marshal(p)
	return strings.NewReader(fmt.Sprintf(`{"peer":%s,"msgId":%d,"cachedOnly":%t}`, peer, id, local))
}

func attachmentResponse(t *testing.T, h *telHub, p tgbridge.Peer, id int, local bool, download telAttachmentDownload) *httptest.ResponseRecorder {
	t.Helper()
	if download == nil {
		download = func(context.Context, tgbridge.Peer, int, func(*tgbridge.Attachment) (io.Writer, error)) error {
			t.Fatal("unexpected Telegram request")
			return nil
		}
	}
	w := httptest.NewRecorder()
	h.serveAttachment(w, httptest.NewRequest("POST", "/api/tel/attachment", attachmentRequestBody(p, id, local)), download, nil)
	return w
}

func cacheTestAttachment(t *testing.T, h *telHub, p tgbridge.Peer, id int) {
	t.Helper()
	cache := attachmentResponse(t, h, p, id, false, func(_ context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, error)) error {
		out, err := begin(&tgbridge.Attachment{Name: "secret.pdf", MIME: "application/pdf", MediaID: 93, Size: int64(len(attachmentText))})
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, attachmentText)
		return err
	})
	if cache.Code != 200 || cache.Body.String() != attachmentText {
		t.Fatal(cache.Code, cache.Body.String())
	}
}

func TestTelAttachmentPersistenceAndIsolation(t *testing.T) {
	s := newTelTestServer(t)
	cacheTestAttachment(t, s.tel, attachmentPeer, 4)
	dir := attachmentDir(telCachePath(s.tel.dir))
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("blob files %v: %v", files, err)
	}
	for _, path := range []string{telCachePath(s.tel.dir), filepath.Join(dir, files[0].Name())} {
		raw, err := os.ReadFile(path)
		if err != nil || bytes.Contains(raw, []byte(attachmentText)) || bytes.Contains(raw, []byte("secret.pdf")) {
			t.Fatalf("unencrypted or missing file %s: %v", path, err)
		}
	}
	s.tel = newTelHub(s, s.dataDir)
	for _, local := range []bool{false, true} {
		hit := attachmentResponse(t, s.tel, attachmentPeer, 4, local, nil)
		if hit.Code != 200 || hit.Body.String() != attachmentText || hit.Header().Get("X-Attachment-Name") != "secret.pdf" || hit.Header().Get("X-Attachment-Mime") != "application/pdf" {
			t.Fatal(hit)
		}
	}
	for _, p := range []tgbridge.Peer{{Kind: "user", ID: 7}, {Kind: "channel", ID: 8}} {
		if w := attachmentResponse(t, s.tel, p, 4, true, nil); w.Code != 404 {
			t.Fatal(w)
		}
	}
	if w := attachmentResponse(t, s.tel, attachmentPeer, 5, true, nil); w.Code != 404 {
		t.Fatal(w)
	}
	const secondID = "0000000000000001"
	if err := s.editTelAccounts(func([]telAccount) ([]telAccount, error) { return []telAccount{{ID: secondID}}, nil }); err != nil {
		t.Fatal(err)
	}
	second := s.telAccountHub(secondID)
	if w := attachmentResponse(t, second, attachmentPeer, 4, true, nil); w.Code != 404 {
		t.Fatal(w)
	}
	cacheTestAttachment(t, second, attachmentPeer, 4)
	size := func(h *telHub) int64 { return fileSize(telCachePath(h.dir)) + int64(len(attachmentText)) }
	wantSecond := size(second)
	checkSize := func(want int64) {
		t.Helper()
		got, err := s.telCacheSize()
		if got != want || err != nil {
			t.Fatalf("size %d, want %d: %v", got, want, err)
		}
	}
	checkSize(size(s.tel) + wantSecond)
	if err := s.tel.wipeSession(); err != nil {
		t.Fatal(err)
	}
	checkSize(wantSecond)
	if w := attachmentResponse(t, second, attachmentPeer, 4, true, nil); w.Code != 200 {
		t.Fatal(w)
	}
	if err := s.clearTelCaches(); err != nil {
		t.Fatal(err)
	}
	checkSize(0)
	if w := attachmentResponse(t, second, attachmentPeer, 4, true, nil); w.Code != 404 {
		t.Fatal(w)
	}
}

func TestTelAttachmentInvalidation(t *testing.T) {
	changes := map[string]func(*telCache){
		"edit": func(c *telCache) {
			c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Media: "file", MediaID: 93, EditDate: 1}})
		},
		"cursor gap": func(c *telCache) { c.invalidateForResync() },
		"same-second replacement": func(c *telCache) {
			c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Media: "file", MediaID: 94}})
		},
		"protected message": func(c *telCache) {
			c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Media: "file", MediaID: 93, Protected: true}})
		},
		"timer": func(c *telCache) {
			c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Timed: true}})
		},
		"expiring": func(c *telCache) { c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Expires: 1}}) },
		"protected dialog": func(c *telCache) {
			p := attachmentPeer
			p.Protected = true
			c.MergeDialogs([]tgbridge.Dialog{{Peer: p}})
		},
		"deleted":        func(c *telCache) { c.ApplyDeletes([]tgbridge.Deletion{{ChannelID: 7, IDs: []int{4}}}) },
		"forgotten peer": func(c *telCache) { c.ForgetPeer([]string{telCacheKey(attachmentPeer)}) },
		"clear": func(c *telCache) {
			if err := c.Forget(); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range changes {
		for _, pending := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pending=%t", name, pending), func(t *testing.T) {
				s := newTelTestServer(t)
				c := s.tel.store()
				if pending {
					e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
					w := c.stageAttachment(e, &tgbridge.Attachment{Size: 3, MediaID: 93})
					_, _ = w.Write([]byte("PDF"))
					change(c)
					c.finishAttachment(e, w, true)
				} else {
					cacheTestAttachment(t, s.tel, attachmentPeer, 4)
					change(c)
				}
				if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 404 {
					t.Fatal(w)
				}
				if n := dirSize(attachmentDir(c.path)); n != 0 {
					t.Fatalf("%d encrypted bytes retained", n)
				}
			})
		}
	}
}

func TestTelAttachmentPendingDuplicate(t *testing.T) {
	s := newTelTestServer(t)
	c := s.tel.store()
	e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
	stage := c.stageAttachment(e, &tgbridge.Attachment{Size: 3, MediaID: 93})
	_, _ = stage.Write([]byte("PD"))
	if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 404 {
		t.Fatal(w)
	}
	if w := attachmentResponse(t, s.tel, attachmentPeer, 4, false, nil); w.Code != 409 {
		t.Fatal(w)
	}
	_, _ = stage.Write([]byte("F"))
	c.finishAttachment(e, stage, true)
	if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 200 || w.Body.String() != "PDF" {
		t.Fatal(w)
	}
}

func TestTelAttachmentFailedTransfers(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		success    bool
	}{{"short", "PD", true}, {"cancelled", "PDF", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTelTestServer(t)
			c := s.tel.store()
			e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
			w := c.stageAttachment(e, &tgbridge.Attachment{Size: 3, MediaID: 93})
			_, _ = io.WriteString(w, tc.data)
			c.finishAttachment(e, w, tc.success)
			if n := dirSize(attachmentDir(c.path)); n != 0 {
				t.Fatalf("left %d bytes", n)
			}
			if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 404 {
				t.Fatal(w)
			}
		})
	}
}

func TestTelAttachmentCleanupRequiresReadableIndex(t *testing.T) {
	for _, mode := range []string{"locked", "corrupt", "missing"} {
		t.Run(mode, func(t *testing.T) {
			s := newTelTestServer(t)
			cacheTestAttachment(t, s.tel, attachmentPeer, 4)
			c := s.tel.store()
			switch mode {
			case "locked":
				if err := c.tc.setPassphrase("pass"); err != nil {
					t.Fatal(err)
				}
				forgetTelKey(c.tc.dir)
			case "corrupt":
				if err := os.WriteFile(c.path, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(c.path); err != nil {
					t.Fatal(err)
				}
			}
			s.tel = newTelHub(s, s.dataDir)
			if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 404 {
				t.Fatal(w)
			}
			if n := dirSize(attachmentDir(c.path)); n != int64(len(attachmentText)) {
				t.Fatalf("cleanup removed encrypted bytes: %d", n)
			}
			if mode == "locked" {
				if _, err := unlockTelCrypto(s.tel.dir, "pass"); err != nil {
					t.Fatal(err)
				}
				defer forgetTelKey(c.tc.dir)
				if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 200 {
					t.Fatal(w)
				}
			}
		})
	}
}

func TestTelAttachmentDeletionNamespaces(t *testing.T) {
	s := newTelTestServer(t)
	peers := []tgbridge.Peer{{Kind: "group", ID: 7}, {Kind: "group", ID: 7, AccessHash: 77}, {Kind: "user", ID: 7}, {Kind: "channel", ID: 8}}
	for _, p := range peers {
		cacheTestAttachment(t, s.tel, p, 4)
	}
	c := s.tel.store()
	c.ApplyDeletes([]tgbridge.Deletion{{IDs: []int{4}}})
	for i, want := range []int{404, 200, 404, 200} {
		if w := attachmentResponse(t, s.tel, peers[i], 4, true, nil); w.Code != want {
			t.Fatalf("box deletion peer %+v: %d", peers[i], w.Code)
		}
	}
	c.ApplyDeletes([]tgbridge.Deletion{{ChannelID: 7, IDs: []int{4}}})
	if w := attachmentResponse(t, s.tel, peers[1], 4, true, nil); w.Code != 404 {
		t.Fatal(w)
	}
	if w := attachmentResponse(t, s.tel, peers[3], 4, true, nil); w.Code != 200 {
		t.Fatal(w)
	}
}

func TestTelAttachmentCorruptBlobMiss(t *testing.T) {
	s := newTelTestServer(t)
	cacheTestAttachment(t, s.tel, attachmentPeer, 4)
	dir := attachmentDir(s.tel.store().path)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	path := filepath.Join(dir, files[0].Name())
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, len(attachmentText)), 0600); err != nil {
		t.Fatal(err)
	}
	if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Code != 404 {
		t.Fatal(w)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("lookup removed unreadable blob", err)
	}
	cacheTestAttachment(t, s.tel, attachmentPeer, 4)
	if w := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); w.Body.String() != attachmentText {
		t.Fatal(w)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("replacement retained corrupt file", err)
	}
}

func TestTelAttachmentDuplicateDuringTransfer(t *testing.T) {
	s := newTelTestServer(t)
	started, release := make(chan struct{}), make(chan struct{})
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		result <- attachmentResponse(t, s.tel, attachmentPeer, 4, false, func(_ context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, error)) error {
			out, err := begin(&tgbridge.Attachment{Size: 3, MediaID: 93})
			if err != nil {
				return err
			}
			if _, err = io.WriteString(out, "P"); err != nil {
				return err
			}
			close(started)
			<-release
			_, err = io.WriteString(out, "DF")
			return err
		})
	}()
	<-started
	req := httptest.NewRequest("POST", "/", attachmentRequestBody(attachmentPeer, 4, false))
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	w := httptest.NewRecorder()
	s.handleTelAttachment(w, req.WithContext(ctx))
	n := telAttachmentSize(s.tel.store().path)
	close(release)
	original := <-result
	if w.Code != 409 || original.Code != 200 || n != 0 {
		t.Fatalf("duplicate %d, original %d, published bytes during download %d", w.Code, original.Code, n)
	}
	if hit := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); hit.Body.String() != "PDF" {
		t.Fatal(hit)
	}
}

func TestTelCheckpointResumeAfterTornRecord(t *testing.T) {
	s := newTelTestServer(t)
	c := s.tel.store()
	a := &tgbridge.Attachment{Name: "secret.pdf", Size: 9, MediaID: 93}
	e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
	w, offset, err := c.resumeAttachment(e, a)
	if err != nil || offset != 0 {
		t.Fatal(offset, err)
	}
	for _, chunk := range []string{"abc", "def"} {
		if _, err := io.WriteString(w, chunk); err != nil {
			t.Fatal(err)
		}
	}
	path := w.f.Name()
	if err := w.f.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(path, st.Size()-1); err != nil {
		t.Fatal(err)
	}
	c = loadTelCache(s.tel.dir)
	e, _, _ = c.attachmentRequest(attachmentPeer, 4, false)
	w, offset, err = c.resumeAttachment(e, a)
	if err != nil || offset != 3 {
		t.Fatal(offset, err)
	}
	if _, err = io.WriteString(w, "DEFghi"); err != nil {
		t.Fatal(err)
	}
	if !c.finishAttachment(e, w, true) {
		t.Fatal("failed to publish")
	}
	c = loadTelCache(s.tel.dir)
	_, r, err := c.attachmentRequest(attachmentPeer, 4, true)
	if err != nil || r == nil {
		t.Fatal(r, err)
	}
	defer r.Close()
	b, err := io.ReadAll(r.reader)
	if err != nil || string(b) != "abcDEFghi" {
		t.Fatal(string(b), err)
	}
}

func TestTelCheckpointInvalidation(t *testing.T) {
	changes := map[string]func(*telCache){
		"clear": func(c *telCache) {
			if err := c.Forget(); err != nil {
				t.Fatal(err)
			}
		},
		"delete": func(c *telCache) { c.ApplyDeletes([]tgbridge.Deletion{{ChannelID: 7, IDs: []int{4}}}) },
		"edit": func(c *telCache) {
			c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Media: "file", MediaID: 94}})
		},
		"protected": func(c *telCache) {
			p := attachmentPeer
			p.Protected = true
			c.MergeDialogs([]tgbridge.Dialog{{Peer: p}})
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			c := loadTelCache(t.TempDir())
			e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			if !c.bindAttachmentCancel(e, stop) {
				t.Fatal("reservation lost")
			}
			w, _, err := c.resumeAttachment(e, &tgbridge.Attachment{Size: 6, MediaID: 93})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = w.Write([]byte("abc")); err != nil {
				t.Fatal(err)
			}
			change(c)
			if ctx.Err() == nil {
				t.Fatal("transfer still running")
			}
			if _, err = w.Write([]byte("def")); err == nil {
				t.Fatal("revoked writer accepted bytes")
			}
			if c.finishAttachment(e, w, true) {
				t.Fatal("stale writer published")
			}
			reopened := loadTelCache(filepath.Dir(c.path))
			if n, total, ready := reopened.attachmentProgress(attachmentPeer, 4); n != 0 || total != 0 || ready {
				t.Fatal(n, total, ready)
			}
			if size := dirSize(attachmentDir(c.path)); size != 0 {
				t.Fatal(size)
			}
		})
	}
}

func TestTelCheckpointRevalidatesIdentityAndPrefix(t *testing.T) {
	for _, name := range []string{"same", "media", "edit", "size", "tampered"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			c := loadTelCache(dir)
			a := &tgbridge.Attachment{Size: 12, Name: "secret.txt", MediaID: 93}
			e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
			w, _, err := c.resumeAttachment(e, a)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{"first", "second"} {
				if _, err := io.WriteString(w, s); err != nil {
					t.Fatal(err)
				}
			}
			path := w.f.Name()
			c.finishAttachment(e, w, false)
			raw, err := os.ReadFile(path)
			if err != nil || bytes.Contains(raw, []byte("first")) || bytes.Contains(raw, []byte("second")) {
				t.Fatal("plaintext checkpoint", err)
			}
			if b, err := os.ReadFile(c.path); err != nil || bytes.Contains(b, []byte(a.Name)) {
				t.Fatal("plaintext metadata", err)
			}
			if _, r, _ := c.attachmentRequest(attachmentPeer, 4, true); r != nil {
				t.Fatal("served partial")
			}
			want := int64(0)
			switch name {
			case "same":
				want = 11
			case "media":
				a.MediaID++
			case "edit":
				a.EditDate++
			case "size":
				a.Size++
			case "tampered":
				want = 5
				raw[len(raw)-1] ^= 1
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			c = loadTelCache(dir)
			n, total, ready := c.attachmentProgress(attachmentPeer, 4)
			if (name == "tampered" && n != 5) || (name != "tampered" && n != 11) || total != 12 || ready {
				t.Fatal(n, total, ready)
			}
			e, _, _ = c.attachmentRequest(attachmentPeer, 4, false)
			w, n, err = c.resumeAttachment(e, a)
			if err != nil || n != want {
				t.Fatal(n, want, err)
			}
			if name == "tampered" {
				if _, err := w.Write([]byte("repair")); err != nil {
					t.Fatal(err)
				}
				repaired, err := os.ReadFile(path)
				pivot := attachmentHeader + 5 + 16
				if err != nil || !bytes.Equal(raw[:pivot], repaired[:pivot]) || bytes.Equal(raw[pivot+4:pivot+attachmentHeader], repaired[pivot+4:pivot+attachmentHeader]) {
					t.Fatal("prefix changed or nonce reused", err)
				}
			}
			c.finishAttachment(e, w, false)
		})
	}
}

func TestTelCheckpointRevalidateAfterCursorGap(t *testing.T) {
	c := loadTelCache(t.TempDir())
	a := &tgbridge.Attachment{Size: 6, MediaID: 93}
	e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
	w, _, err := c.resumeAttachment(e, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(w, "abc"); err != nil {
		t.Fatal(err)
	}
	c.invalidateForResync()
	if c.finishAttachment(e, w, true) {
		t.Fatal("revoked writer published")
	}
	e, _, _ = c.attachmentRequest(attachmentPeer, 4, false)
	w, offset, err := c.resumeAttachment(e, a)
	if err != nil || offset != 3 {
		t.Fatal(offset, err)
	}
	c.finishAttachment(e, w, false)
}

func TestTelLegacyStickerKeepsDownloadedRepresentation(t *testing.T) {
	s := newTelTestServer(t)
	c := s.tel.store()
	key := telCacheKey(attachmentPeer)
	legacy := tgbridge.Message{ID: 4, Media: tgbridge.MediaSticker, MediaName: "🙂", MediaSize: 3}
	c.MergeThread(key, []tgbridge.Message{legacy})
	e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
	w, _, err := c.resumeAttachment(e, &tgbridge.Attachment{Size: 3, Name: "s.webp", MIME: "image/webp", MediaID: 93})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("abc")); err != nil || !c.finishAttachment(e, w, true) {
		t.Fatal(err)
	}
	// Simulate an existing sealed cache written by the previous version:
	// the blob metadata contains the ID but the message still lacks it.
	c.data.Threads[key].Msgs[0].MediaID = 0
	c.save()
	c = loadTelCache(s.tel.dir)
	c.MergeThread(key, []tgbridge.Message{legacy})
	s.tel = newTelHub(s, s.dataDir)
	c = s.tel.store()
	if msgs := c.Thread(key); len(msgs) != 1 || msgs[0].MediaID != 93 {
		t.Fatalf("lost resolved sticker identity: %+v", msgs)
	}
	wr := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil)
	if wr.Code != 200 || wr.Header().Get("X-Attachment-Media-Id") != "93" || wr.Body.String() != "abc" {
		t.Fatal(wr)
	}
	replacement := legacy
	replacement.MediaID = 94
	c.MergeThread(key, []tgbridge.Message{replacement})
	if wr := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil); wr.Code != 404 {
		t.Fatal("served replaced sticker", wr)
	}
}

func TestTelCheckpointFullFileRevalidatedAfterGap(t *testing.T) {
	c := loadTelCache(t.TempDir())
	a := &tgbridge.Attachment{Size: 3, MediaID: 93}
	e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
	w, _, err := c.resumeAttachment(e, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("abc")); err != nil || !c.finishAttachment(e, w, true) {
		t.Fatal(err)
	}
	c.invalidateForResync()
	if _, r, _ := c.attachmentRequest(attachmentPeer, 4, true); r != nil {
		t.Fatal("served unconfirmed media after gap")
	}
	e, _, _ = c.attachmentRequest(attachmentPeer, 4, false)
	w, n, err := c.resumeAttachment(e, a)
	if err != nil || n != a.Size || !c.finishAttachment(e, w, true) {
		t.Fatal(n, err)
	}
}

func TestTelCheckpointIsolationAndBackup(t *testing.T) {
	dir := t.TempDir()
	c := loadTelCache(dir)
	c.MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Media: "file", MediaID: 93}})
	e, _, _ := c.attachmentRequest(attachmentPeer, 4, false)
	w, _, err := c.resumeAttachment(e, &tgbridge.Attachment{Size: 6, MediaID: 93})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	c.finishAttachment(e, w, false)
	backup, err := c.export()
	if err != nil || bytes.Contains(backup, []byte("partials")) || bytes.Contains(backup, []byte(w.entry.File)) {
		t.Fatal("checkpoint metadata in backup", err)
	}
	other := loadTelCacheWithKey(filepath.Join(dir, "other-account"), dir)
	other.importFrom(backup)
	if n, total, ready := other.attachmentProgress(attachmentPeer, 4); n != 0 || total != 0 || ready {
		t.Fatal(n, total, ready)
	}
	if n, total, ready := c.attachmentProgress(attachmentPeer, 4); n != 3 || total != 6 || ready {
		t.Fatal(n, total, ready)
	}
}

func TestRepeatedTelegramStickerUsesAccountCache(t *testing.T) {
	s := newTelTestServer(t)
	source := attachmentPeer
	target := tgbridge.Peer{Kind: tgbridge.PeerUser, ID: 11}
	sticker := tgbridge.Message{ID: 4, Media: tgbridge.MediaSticker, MediaID: 93, MediaSize: int64(len(attachmentText))}
	s.tel.store().MergeThread(telCacheKey(source), []tgbridge.Message{sticker})
	w := attachmentResponse(t, s.tel, source, sticker.ID, false, func(_ context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, error)) error {
		out, err := begin(&tgbridge.Attachment{Name: "sticker.webp", MIME: "image/webp", MediaID: sticker.MediaID, Size: sticker.MediaSize})
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, attachmentText)
		return err
	})
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	s.tel = newTelHub(s, s.dataDir)
	sticker.ID, sticker.EditDate = 9, 100
	protected, timed, other, unknown, ordinary := sticker, sticker, sticker, sticker, sticker
	protected.ID, protected.Protected = 10, true
	timed.ID, timed.Timed = 11, true
	other.ID, other.MediaID = 12, 94
	unknown.ID, unknown.MediaID = 13, 0
	ordinary.ID, ordinary.Media = 14, tgbridge.MediaFile
	s.tel.store().MergeThread(telCacheKey(target), []tgbridge.Message{sticker, protected, timed, other, unknown, ordinary})

	status, err := s.tel.attachmentJobRequest(target, sticker.ID, false, false, nil)
	if err != nil || status.State != "ready" || status.Received != sticker.MediaSize {
		t.Errorf("repeated sticker status %+v: %v", status, err)
	}
	hit := attachmentResponse(t, s.tel, target, sticker.ID, true, nil)
	if hit.Code != 200 || hit.Body.String() != attachmentText || hit.Header().Get("X-Attachment-Media-Id") != "93" {
		t.Errorf("repeated sticker cache response %d", hit.Code)
	}
	for _, m := range []tgbridge.Message{protected, timed, other, unknown, ordinary} {
		if w := attachmentResponse(t, s.tel, target, m.ID, true, nil); w.Code != 404 {
			t.Errorf("unmatched or restricted row %d served from cache: %d", m.ID, w.Code)
		}
	}
	const secondID = "0000000000000001"
	if err := s.editTelAccounts(func([]telAccount) ([]telAccount, error) { return []telAccount{{ID: secondID}}, nil }); err != nil {
		t.Fatal(err)
	}
	second := s.telAccountHub(secondID)
	second.store().MergeThread(telCacheKey(target), []tgbridge.Message{sticker})
	if w := attachmentResponse(t, second, target, sticker.ID, true, nil); w.Code != 404 {
		t.Errorf("cross-account cache hit: %d", w.Code)
	}
	files, err := os.ReadDir(attachmentDir(telCachePath(s.tel.dir)))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one cached blob, got %d: %v", len(files), err)
	}
	if err := os.WriteFile(filepath.Join(attachmentDir(telCachePath(s.tel.dir)), files[0].Name()), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	status, err = s.tel.attachmentJobRequest(target, sticker.ID, false, false, nil)
	if err != nil || status.State != "idle" {
		t.Errorf("damaged reusable blob reported ready: %+v, %v", status, err)
	}
}

func TestTelegramPhotoQualityUsesSeparateCacheEntries(t *testing.T) {
	s := newTelTestServer(t)
	request := func(quality, content string, onlyCached bool) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"peer":{"kind":"channel","id":"7"},"msgId":4,"photoQuality":%q,"cachedOnly":%t}`, quality, onlyCached)
		s.tel.serveAttachment(w, httptest.NewRequest("POST", "/", strings.NewReader(body)), func(_ context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, error)) error {
			if onlyCached {
				t.Fatal("cache-only path called Telegram")
			}
			out, err := begin(&tgbridge.Attachment{Name: "photo.jpg", MIME: "image/jpeg", MediaID: 93, Size: int64(len(content))})
			if err != nil {
				return err
			}
			_, err = io.WriteString(out, content)
			return err
		}, nil)
		return w
	}
	for _, tc := range []struct{ quality, data string }{{"", "small"}, {"x", "larger photo"}} {
		if w := request(tc.quality, tc.data, false); w.Code != 200 || w.Body.String() != tc.data {
			t.Errorf("quality %q response %d: %s", tc.quality, w.Code, w.Body)
		}
	}
	s.tel = newTelHub(s, s.dataDir)
	if w := request("x", "", true); w.Code != 200 || w.Body.String() != "larger photo" {
		t.Errorf("large cached photo: %d %s", w.Code, w.Body)
	}
	if w := request("", "", true); w.Code != 200 || w.Body.String() != "small" {
		t.Errorf("small cached photo: %d %s", w.Code, w.Body)
	}
	if w := request("../x", "", true); w.Code != 400 {
		t.Errorf("invalid photo quality returned %d", w.Code)
	}
	s.tel.store().MergeThread(telCacheKey(attachmentPeer), []tgbridge.Message{{ID: 4, Media: tgbridge.MediaPhoto, MediaID: 94}})
	for _, quality := range []string{"", "x"} {
		if w := request(quality, "", true); w.Code != 404 {
			t.Errorf("old photo at quality %q returned %d", quality, w.Code)
		}
	}
}

func TestTelegramSlideshowCacheUsesPhotoIdentity(t *testing.T) {
	s := newTelTestServer(t)
	c := s.tel.store()
	p := attachmentPeer
	row := tgbridge.Message{ID: 4, Slides: []tgbridge.PhotoSlide{{MediaID: 71, MediaSize: 1}, {MediaID: 72, MediaSize: 1}}}
	c.MergeThread(telCacheKey(p), []tgbridge.Message{row})
	for _, id := range []int64{71, 72} {
		e, _, err := c.attachmentRequest(p, row.ID, false, telAttachmentVariant{slide: id})
		if err != nil || e == nil {
			t.Fatalf("reserve slide %d: %v", id, err)
		}
		writer := c.stageAttachment(e, &tgbridge.Attachment{MediaID: id, Size: 1, MIME: "image/jpeg"})
		if writer == nil {
			t.Fatalf("stage slide %d", id)
		}
		if _, err := writer.Write([]byte{byte(id)}); err != nil {
			t.Fatal(err)
		}
		c.finishAttachment(e, writer, true)
	}
	check := func(id int64, available bool) {
		t.Helper()
		_, hit, err := c.attachmentRequest(p, row.ID, true, telAttachmentVariant{slide: id})
		if !available && hit == nil {
			return
		}
		if hit == nil || err != nil || !available {
			t.Fatalf("slide %d cache availability = %v, %v", id, hit != nil, err)
		}
		defer hit.Close()
		data, err := io.ReadAll(hit.reader)
		if err != nil || !bytes.Equal(data, []byte{byte(id)}) {
			t.Fatalf("slide %d read another slide's data: %v, %v", id, data, err)
		}
	}
	check(71, true)
	check(72, true)
	row.Slides = row.Slides[1:]
	c.MergeThread(telCacheKey(p), []tgbridge.Message{row})
	check(71, false)
	check(72, true)
	row.Protected = true
	c.MergeThread(telCacheKey(p), []tgbridge.Message{row})
	check(72, false)
}

func TestSlideshowBeyondHistoryLimit(t *testing.T) {
	c := newTelTestServer(t).tel.store()
	p := attachmentPeer
	key := telCacheKey(p)
	newer := make([]tgbridge.Message, telCacheMaxPerThread)
	for i := range newer {
		newer[i].ID = 10 + i
	}
	c.MergeThread(key, newer)
	row := tgbridge.Message{ID: 4, Slides: []tgbridge.PhotoSlide{{MediaID: 71, MediaSize: 1}}}
	c.MergeThread(key, []tgbridge.Message{row})
	v := telAttachmentVariant{slide: 71}
	e, _, err := c.attachmentRequest(p, row.ID, false, v)
	if err != nil || e == nil {
		t.Fatalf("older page cannot start a slide download: %v", err)
	}
	w := c.stageAttachment(e, &tgbridge.Attachment{MediaID: 71, Size: 1, MIME: "image/jpeg"})
	if w == nil {
		t.Fatal("older slide was rejected after bridge validation")
	}
	if _, err := w.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	c.finishAttachment(e, w, true)
	if _, hit, err := c.attachmentRequest(p, row.ID, true, v); hit == nil || err != nil {
		t.Fatalf("missing older slide: %v", err)
	} else {
		hit.Close()
	}
	row.Slides = nil
	c.MergeThread(key, []tgbridge.Message{row})
	if _, _, ready := c.attachmentProgress(p, row.ID, v); ready {
		t.Fatal("removed slide still available beyond the history limit")
	}
}

func TestThreadCacheDoesNotSplitLeadingAlbum(t *testing.T) {
	c := newTelTestServer(t).tel.store()
	key := telCacheKey(attachmentPeer)
	msgs := make([]tgbridge.Message, telCacheMaxPerThread+1)
	for i := range msgs {
		msgs[i].ID = i + 1
		msgs[i].AlbumID = "0"
	}
	for i := 0; i < 3; i++ {
		msgs[i].AlbumID = "-9007199254740993"
	}
	c.MergeThread(key, msgs)
	got := c.Thread(key)
	if len(got) != len(msgs)-3 || got[0].ID != 4 {
		t.Fatalf("cached a partial album at the history boundary: %d rows", len(got))
	}
}
