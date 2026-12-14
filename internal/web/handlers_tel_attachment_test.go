package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelAttachmentFlushesBeforeCompletion(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := beginTelAttachment(w, &tgbridge.Attachment{Name: "گزارش.pdf", MIME: "application/pdf", Size: 102401})
		io.WriteString(out, "start")
		<-release
		io.WriteString(out, strings.Repeat("x", 102396))
	}))
	defer server.Close()
	defer close(release)
	client := server.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength != 102401 || resp.Header.Get("X-Attachment-Mime") != "application/pdf" {
		t.Fatalf("unexpected attachment response %s %v", resp.Status, resp.Header)
	}
	first := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "start" {
		t.Fatalf("first part %q: %v", first, err)
	}
}

func TestTelAttachmentUnknownAccount(t *testing.T) {
	s := newTelTestServer(t)
	r := httptest.NewRequest(http.MethodPost, "/api/tel/attachment", strings.NewReader(`{"peer":{"kind":"channel","id":"7"},"msgId":4}`))
	r.Header.Set(telAccountHeader, "0000000000000000")
	w := httptest.NewRecorder()
	s.handleTelAttachment(w, r)
	if w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected response %d %v", w.Code, w.Header())
	}
}

func TestTelAttachmentCachedOnlyMiss(t *testing.T) {
	s := newTelTestServer(t)
	w := httptest.NewRecorder()
	s.handleTelAttachment(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"peer":{"kind":"channel","id":"7"},"msgId":4,"cachedOnly":true}`)))
	if w.Code != http.StatusNotFound {
		t.Fatalf("local miss returned %d: %s", w.Code, w.Body.String())
	}
}
