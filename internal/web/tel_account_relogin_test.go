package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelAccountRelogin(t *testing.T) {
	const second = "0000000000000001"
	for _, id := range []string{"primary", second} {
		t.Run(id, func(t *testing.T) {
			s := newTelTestServer(t)
			if err := s.saveProfiles(&ProfileList{TelAuthorized: true}); err != nil {
				t.Fatal(err)
			}
			if err := s.editTelAccounts(func([]telAccount) ([]telAccount, error) { return []telAccount{{ID: second, Authorized: true}}, nil }); err != nil {
				t.Fatal(err)
			}
			h, other := s.tel, s.telAccountHub(second)
			if id == second {
				h, other = other, h
			}
			channels := []tgbridge.Peer{{Kind: "channel", ID: 42}}
			for _, hub := range []*telHub{h, other} {
				hub.recordUnread(2)
				hub.markChannelsResynced(hub.unresyncedChannels(channels))
			}
			gen := h.wipes.Load()
			key := telCacheKey(channels[0])
			for _, hub := range []*telHub{h, other} {
				hub.store().PutDialogs([]tgbridge.Dialog{{Peer: channels[0]}})
				hub.store().MergeThread(key, []tgbridge.Message{{ID: 1, Text: "previous"}})
			}
			req := httptest.NewRequest(http.MethodPost, "/api/tel/auth", strings.NewReader(`{"action":"logout"}`))
			req.Header.Set(telAccountHeader, id)
			rec := httptest.NewRecorder()
			s.handleTelAuth(rec, req)
			if rec.Code != 200 || h.wasAuthorized() || !other.wasAuthorized() {
				t.Fatalf("logout: %d %s", rec.Code, rec.Body)
			}
			if h.applyAuthStatus(gen, true, false) || h.wasAuthorized() {
				t.Fatal("late status restored logged-out account")
			}
			if !h.applyAuthStatus(h.wipes.Load(), true, false) {
				t.Fatal("relogin rejected")
			}
			if h.applyAuthStatus(gen, false, true) || !h.wasAuthorized() {
				t.Fatal("old key error wiped new login")
			}
			if h.applySessionResult(gen, func() { h.store().PutDialogs([]tgbridge.Dialog{{Peer: channels[0]}}) }) {
				t.Fatal("late dialog page accepted")
			}
			for _, cache := range []*telCache{h.store(), loadTelCacheWithKey(h.dir, h.keyDir())} {
				if len(cache.Dialogs()) != 0 || len(cache.Thread(key)) != 0 {
					t.Fatal("previous conversations survived logout")
				}
			}
			if len(other.store().Thread(key)) != 1 || len(other.store().Dialogs()) != 1 {
				t.Fatal("other account cache cleared")
			}
			h.rememberIdentity(telIdentity{Name: "New"}, h.wipes.Load())
			h.rememberIdentity(telIdentity{Name: "Old"}, gen)
			if got := h.identity(); got == nil || got.Name != "New" {
				t.Error("late identity replaced new login")
			}
			if n := h.recordUnread(12); n != 0 {
				t.Errorf("first unread total reported %d arrivals", n)
			}
			if len(h.unresyncedChannels(channels)) != 1 {
				t.Error("previous login suppressed channel refresh")
			}
			if other.recordUnread(5) != 3 || len(other.unresyncedChannels(channels)) != 0 {
				t.Error("other account lost watcher state")
			}
		})
	}
}
