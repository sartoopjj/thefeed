package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelCachedAttachmentRange(t *testing.T) {
	const payload = "abcdefghijk"
	for _, test := range []struct {
		header, validator string
		code              int
		span, body        string
	}{
		{"", "", 200, "", payload},
		{"bytes=5-", `"current"`, 206, "bytes 5-10/11", "fghijk"},
		{"bytes=5-", `"old"`, 200, "", payload},
		{"bytes=11-", "", 416, "bytes */11", ""},
		{"bytes=-4", "", 416, "bytes */11", ""},
		{"bytes=0-,4-", "", 416, "bytes */11", ""},
	} {
		req := httptest.NewRequest("POST", "/", nil)
		req.Header.Set("Range", test.header)
		req.Header.Set("If-Range", test.validator)
		w := httptest.NewRecorder()
		serveTelAttachmentRange(w, req, strings.NewReader(payload), &tgbridge.Attachment{Size: int64(len(payload))}, `"current"`)
		if w.Code != test.code || w.Body.String() != test.body || w.Header().Get("Content-Range") != test.span || w.Header().Get("ETag") != `"current"` {
			t.Fatalf("range %q validator %q: %d %v %q", test.header, test.validator, w.Code, w.Header(), w.Body.String())
		}
	}
}

func TestTelCachedRangeAfterBrowserReconnect(t *testing.T) {
	s := newTelTestServer(t)
	cacheTestAttachment(t, s.tel, attachmentPeer, 4)
	const body = `{"peer":{"kind":"channel","id":"7"},"msgId":4,"cachedOnly":true}`
	fetch := func(offset, tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/tel/attachment", strings.NewReader(body))
		r.Header.Set("Range", offset)
		r.Header.Set("If-Range", tag)
		w := httptest.NewRecorder()
		s.handleTelAttachment(w, r)
		return w
	}
	first := fetch("", "")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || tag == "" || first.Body.String() != attachmentText {
		t.Fatalf("initial cached response: status %d, ETag %q", first.Code, tag)
	}
	s.tel = newTelHub(s, s.dataDir)
	second := fetch("bytes=4-", tag)
	if second.Code != 206 || first.Body.String()[:4]+second.Body.String() != attachmentText || second.Header().Get("ETag") != tag {
		t.Fatalf("reconnected response: status %d, ETag %q", second.Code, second.Header().Get("ETag"))
	}
}
