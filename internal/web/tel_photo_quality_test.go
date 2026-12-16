package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelPhotoRestoreAndPreferenceAcrossPorts(t *testing.T) {
	s := newTelTestServer(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/info", s.handleTelInfo)
	mux.HandleFunc("/quality", s.handleTelPhotoQuality)
	mux.HandleFunc("/attachment", s.handleTelAttachment)
	first, second := httptest.NewServer(mux), httptest.NewServer(mux)
	defer first.Close()
	defer second.Close()
	call := func(server *httptest.Server, path, body, account string, into any) {
		t.Helper()
		method := http.MethodGet
		if body != "" {
			method = http.MethodPost
		}
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(telAccountHeader, account)
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(into) != nil {
			t.Fatalf("%s returned %d or invalid JSON", path, res.StatusCode)
		}
	}
	account := "0000000000000001"
	if err := s.editTelAccounts(func(accounts []telAccount) ([]telAccount, error) {
		return append(accounts, telAccount{ID: account}), nil
	}); err != nil {
		t.Fatal(err)
	}
	// A photo downloaded before the preference changed is available only in the larger quality.
	peer := tgbridge.Peer{Kind: tgbridge.PeerChannel, ID: 7}
	c := s.tel.store()
	e, _, err := c.attachmentRequest(peer, 4, false, telAttachmentVariant{quality: "x"})
	if err != nil {
		t.Fatal(err)
	}
	w := c.stageAttachment(e, &tgbridge.Attachment{MIME: "image/jpeg", MediaID: 93, Size: 4})
	if w == nil {
		t.Fatal("could not stage cached photo")
	}
	if _, err := w.Write([]byte("JPEG")); err != nil || !c.finishAttachment(e, w, true) {
		t.Fatal("could not cache photo", err)
	}
	const restore = `{"peer":{"kind":"channel","id":"7"},"msgId":4,"mediaId":"93","statusOnly":true,"restorePhoto":true}`
	check := func(server *httptest.Server, wantQuality, wantState string, explicit bool) {
		t.Helper()
		var got telAttachmentStatus
		call(server, "/attachment", restore, "", &got)
		if got.PhotoQuality == nil || *got.PhotoQuality != wantQuality || got.State != wantState || got.ExplicitPhotoQuality != explicit {
			t.Errorf("restore = %+v, want %q/%s (explicit=%v)", got, wantQuality, wantState, explicit)
		}
	}
	check(first, "x", "ready", false)
	choiceBody := func(id, key string, edge int) string {
		return fmt.Sprintf(`{"peer":{"kind":"channel","id":"7"},"msgId":4,"mediaId":"93","id":%q,"photoQuality":%q,"edge":%d}`, id, key, edge)
	}
	save := func(server *httptest.Server, account, id, key string, edge int) {
		t.Helper()
		var result struct{ OK bool }
		call(server, "/quality", choiceBody(id, key, edge), account, &result)
		if !result.OK {
			t.Fatal("photo choice was not saved")
		}
	}
	save(first, "", "s", "", 320)
	save(first, account, "m", "m", 800)
	// Both the preference and manual choice survive a fresh hub and a new port.
	s.tel = newTelHub(s, s.dataDir)
	check(second, "", "idle", true)
	for id, want := range map[string]string{"": "s", account: "m"} {
		var info struct{ PhotoQuality *telPhotoPreference }
		call(second, "/info", "", id, &info)
		if info.PhotoQuality == nil || info.PhotoQuality.ID != want {
			t.Errorf("account %q got %v, want %q", id, info.PhotoQuality, want)
		}
	}
	save(second, "", "x", "x", 1200)
	check(second, "x", "ready", true)
	// A replacement media file or a changed set of variants cannot restore a stale choice.
	s.tel.store().MergeThread(telCacheKey(peer), []tgbridge.Message{{
		ID: 4, Media: tgbridge.MediaPhoto, MediaID: 93, MediaSize: 4,
		PhotoQualities: []tgbridge.PhotoQuality{{ID: "s", Size: 4}},
	}})
	check(second, "", "idle", false)

	var tabs sync.WaitGroup
	saveConcurrently := func(server *httptest.Server, body string) {
		res, err := server.Client().Post(server.URL+"/quality", "application/json", strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Errorf("concurrent choice returned %d", res.StatusCode)
		}
	}
	tabs.Go(func() { saveConcurrently(first, choiceBody("s", "", 320)) })
	tabs.Go(func() { saveConcurrently(second, choiceBody("m", "m", 800)) })
	tabs.Wait()
	var info struct{ PhotoQuality *telPhotoPreference }
	call(second, "/info", "", "", &info)
	if info.PhotoQuality == nil {
		t.Fatal("lost the saved default after writing from two ports")
	}
	var restored telAttachmentStatus
	call(second, "/attachment", restore, "", &restored)
	// The message's one available variant is s, so an unavailable m is ignored.
	if info.PhotoQuality.ID == "s" && !restored.ExplicitPhotoQuality ||
		info.PhotoQuality.ID == "m" && restored.ExplicitPhotoQuality {
		t.Fatalf("the restored choice and preference disagree: %+v, %+v", restored, info.PhotoQuality)
	}
	if err := s.clearTelCaches(); err != nil {
		t.Fatal(err)
	}
	check(second, "", "idle", false)
	var afterClear struct{ PhotoQuality *telPhotoPreference }
	call(second, "/info", "", "", &afterClear)
	if afterClear.PhotoQuality == nil || *afterClear.PhotoQuality != *info.PhotoQuality {
		t.Fatalf("clearing the cache removed the configured quality: %+v", afterClear.PhotoQuality)
	}
}

func TestTelStatsClearsLastReaction(t *testing.T) {
	c := newTelTestServer(t).tel.store()
	key := "channel:7"
	c.MergeThread(key, []tgbridge.Message{{ID: 4, Reactions: []tgbridge.Reaction{{Emoji: "👍", Count: 1}}}})
	c.ApplyStats(key, []tgbridge.MessageStats{{ID: 4, Views: 5}})
	if m := c.Thread(key)[0]; len(m.Reactions) != 1 || m.Views != 5 {
		t.Fatal("a view-only refresh changed the reactions")
	}
	stats := tgbridge.MessageStats{ID: 4, Reactions: []tgbridge.Reaction{}}
	data, err := json.Marshal(stats)
	if err != nil || !strings.Contains(string(data), `"reactions":[]`) {
		t.Fatalf("explicit empty reaction list did not serialize: %s (%v)", data, err)
	}
	if c.ApplyStats(key, []tgbridge.MessageStats{stats}) != 1 || len(c.Thread(key)[0].Reactions) != 0 {
		t.Fatal("the last reaction survived a confirmed empty refresh")
	}
}
