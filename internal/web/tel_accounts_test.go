package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelAccountIsolation(t *testing.T) {
	s := newTelTestServer(t)
	if err := s.saveProfiles(&ProfileList{TelAuthorized: true}); err != nil {
		t.Fatal(err)
	}
	add := httptest.NewRecorder()
	s.handleTelAccounts(add, httptest.NewRequest(http.MethodPost, "/api/tel/accounts", strings.NewReader(`{}`)))
	var created struct{ ID string }
	if add.Code != http.StatusOK || json.Unmarshal(add.Body.Bytes(), &created) != nil || created.ID == "" {
		t.Fatalf("add account: %d %s", add.Code, add.Body)
	}

	s.tel.rememberResume("primary")
	primary := telSeedCache(t, s)
	primary.Title = "Second account only"
	req := httptest.NewRequest(http.MethodGet, "/api/tel/info", nil)
	req.Header.Set("X-Tel-Account", created.ID)
	h := s.telHubOrFail(httptest.NewRecorder(), req)
	if h == nil || h.wasAuthorized() || h.resumeServer() != "" || h.dir == s.tel.dir {
		t.Fatal("new account inherited primary account state")
	}
	h.store().PutDialogs([]tgbridge.Dialog{{Peer: primary}})
	h.store().MergeThread(telCacheKey(primary), []tgbridge.Message{{ID: 9, Text: "Second account only"}})

	check := func(server *Server, id, want string) {
		t.Helper()
		for _, path := range []string{
			"/api/tel/dialogs?cacheOnly=1",
			"/api/tel/history?kind=channel&id=42&accessHash=7&cacheOnly=1",
		} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("X-Tel-Account", id)
			w := httptest.NewRecorder()
			if strings.Contains(path, "history") {
				server.handleTelHistory(w, r)
			} else {
				server.handleTelDialogs(w, r)
			}
			if strings.Contains(w.Body.String(), "Second account only") != (want == "second") || w.Code != http.StatusOK {
				t.Fatalf("account %q %s: %d %s", id, path, w.Code, w.Body)
			}
		}
	}
	check(s, created.ID, "second")
	check(s, "", "primary")
	fresh := &Server{dataDir: s.dataDir}
	fresh.tel = newTelHub(fresh, fresh.dataDir)
	check(fresh, created.ID, "second")

	if err := s.tel.sessionFile().StoreSession(t.Context(), []byte("primary test session")); err != nil {
		t.Fatal(err)
	}
	if err := h.sessionFile().StoreSession(t.Context(), []byte("second test session")); err != nil {
		t.Fatal(err)
	}
	h.rememberAuthorized(true)
	if err := h.setAPICredentials(200, "second-test-app"); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := s.tel.apiCredentials(); id == 200 {
		t.Fatal("account credentials overwrote the primary account")
	}
	h.rememberIdentity(telIdentity{Name: "Second Person", Username: "second_test"}, h.wipes.Load())
	accounts := httptest.NewRecorder()
	s.handleTelAccounts(accounts, httptest.NewRequest(http.MethodGet, "/api/tel/accounts", nil))
	if body := accounts.Body.String(); !strings.Contains(body, "Second Person") ||
		!strings.Contains(body, "second_test") || strings.Contains(body, "second-test-app") {
		t.Fatalf("unexpected account list: %s", body)
	}
	logout := httptest.NewRequest(http.MethodPost, "/api/tel/auth", strings.NewReader(`{"action":"logout"}`))
	logout.Header.Set("X-Tel-Account", created.ID)
	s.handleTelAuth(httptest.NewRecorder(), logout)
	if primarySession, err := s.tel.sessionFile().LoadSession(t.Context()); err != nil || string(primarySession) != "primary test session" {
		t.Fatal("logging out of the second account changed the primary session")
	}
	if h.wasAuthorized() || !s.tel.wasAuthorized() || len(h.store().Dialogs()) != 0 {
		t.Fatal("logging out did not clear only the second account")
	}
	accounts = httptest.NewRecorder()
	s.handleTelAccounts(accounts, httptest.NewRequest(http.MethodGet, "/api/tel/accounts", nil))
	if body := accounts.Body.String(); strings.Contains(body, created.ID) || strings.Contains(body, "Second Person") ||
		strings.Contains(body, "second_test") || !strings.Contains(body, "primary") {
		t.Fatalf("signed out identity is still listed: %s", body)
	}

	req.Header.Set("X-Tel-Account", "../primary")
	w := httptest.NewRecorder()
	s.handleTelInfo(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown account fell back: %d", w.Code)
	}
}

func TestTelAccountIdentity(t *testing.T) {
	s := newTelTestServer(t)
	if err := s.saveProfiles(&ProfileList{TelAuthorized: true}); err != nil {
		t.Fatal(err)
	}
	s.tel.rememberIdentity(telIdentity{Name: "Primary Person", Username: "primary_test"}, s.tel.wipes.Load())
	fresh := newTelHub(s, s.dataDir)
	if got := fresh.identity(); got == nil || got.Username != "primary_test" {
		t.Fatalf("cached identity missing after restart: %+v", got)
	}
	gen := s.tel.wipes.Load()
	if err := s.tel.wipeSession(); err != nil {
		t.Fatal(err)
	}
	s.tel.rememberIdentity(telIdentity{Name: "Late result"}, gen)
	if got := s.tel.store().data.Identity; got != (telIdentity{}) {
		t.Fatalf("signed-out account retained identity: %+v", got)
	}
}

func TestTelWatchAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTelTestServer(t)
		const id = "0000000000000001"
		const key = "test.invalid"
		if err := s.saveProfiles(&ProfileList{Profiles: []Profile{{Config: Config{
			Domain: key, Key: "invalid test key", ServerKey: "invalid test key",
		}}}}); err != nil {
			t.Fatal(err)
		}
		if err := s.editTelAccounts(func([]telAccount) ([]telAccount, error) {
			return []telAccount{{ID: id, LastServer: key, Authorized: true}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		serverCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.resetTelHubs(serverCtx)
		synctest.Wait()
		tick := func() {
			time.Sleep(telWatchInterval)
			synctest.Wait()
		}
		h := s.telHubs[id]
		if h == nil {
			t.Fatal("persisted account has no background watcher before the first HTTP request")
		}
		if err := h.sessionFile().StoreSession(t.Context(), []byte("offline session")); err != nil {
			t.Fatal(err)
		}
		if err := h.setWatch(false); err != nil {
			t.Fatal(err)
		}
		tick()
		if h.currentPhase() != "" {
			t.Fatal("disabled watcher attempted a connection")
		}
		if err := h.setWatch(true); err != nil {
			t.Fatal(err)
		}
		tick()
		if h.currentPhase() != telPhaseDiscover {
			t.Fatal("enabled watcher never attempted the saved config")
		}
	})
}

func TestTelAccountSettingsCaches(t *testing.T) {
	for _, all := range []bool{false, true} {
		s := newTelTestServer(t)
		const id = "0000000000000001"
		if err := s.editTelAccounts(func([]telAccount) ([]telAccount, error) { return []telAccount{{ID: id}}, nil }); err != nil {
			t.Fatal(err)
		}
		hubs := []*telHub{s.tel, s.telAccountHub(id)}
		var want int64
		for i, h := range hubs {
			h.store().PutDialogs([]tgbridge.Dialog{{Peer: tgbridge.Peer{Kind: "user", ID: int64(i + 1)}}})
			if err := h.sessionFile().StoreSession(t.Context(), []byte("session"+h.accountID)); err != nil {
				t.Fatal(err)
			}
			size := fileSize(telCachePath(h.dir))
			if size == 0 {
				t.Fatal("cache fixture missing")
			}
			want += size
		}
		// The secondary account has not been opened since restarting.
		s = &Server{dataDir: s.dataDir}
		s.tel = newTelHub(s, s.dataDir)
		s.tel.store()
		checkStats := func(want int64) {
			t.Helper()
			w := httptest.NewRecorder()
			s.handleCacheStats(w, httptest.NewRequest("GET", "/", nil))
			var stats struct {
				Total  int64
				Caches []struct {
					ID    string
					Bytes int64
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
				t.Fatal(err)
			}
			for _, row := range stats.Caches {
				if row.ID == "telegram" && row.Bytes == want && stats.Total == want {
					return
				}
			}
			t.Fatalf("want %d Telegram bytes, got %s", want, w.Body)
		}
		checkStats(want)
		w := httptest.NewRecorder()
		if all {
			s.handleClearCache(w, httptest.NewRequest("POST", "/", nil))
		} else {
			s.handleCacheClearOne(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"which":"telegram"}`)))
		}
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
		checkStats(0)
		for _, h := range []*telHub{s.tel, s.telAccountHub(id)} {
			if len(h.store().Dialogs()) != 0 {
				t.Fatal("cached dialogs survived clear")
			}
			if b, err := h.sessionFile().LoadSession(t.Context()); err != nil || string(b) != "session"+h.accountID {
				t.Fatal("clearing cache damaged session", err)
			}
		}
	}
}

func TestTelCacheSettingsReportUnreadableAccountList(t *testing.T) {
	s := newTelTestServer(t)
	telSeedCache(t, s)
	if err := os.WriteFile(s.telAccountsPath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method string
		handle http.HandlerFunc
	}{
		{"GET", s.handleCacheStats}, {"POST", s.handleCacheClearOne}, {"POST", s.handleClearCache},
	} {
		w := httptest.NewRecorder()
		c.handle(w, httptest.NewRequest(c.method, "/", strings.NewReader(`{"which":"telegram"}`)))
		if w.Code != http.StatusInternalServerError {
			t.Errorf("incomplete account list: got HTTP %d", w.Code)
		}
	}
}

func TestTelCacheClearBeforeUnlock(t *testing.T) {
	s := newTelTestServer(t)
	tc, err := loadTelCrypto(s.tel.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := tc.setPassphrase("test only"); err != nil {
		t.Fatal(err)
	}
	forgetTelKey(tc.dir)
	if err := s.clearTelCaches(); err != nil {
		t.Fatal(err)
	}
	if _, err := unlockTelCrypto(s.tel.dir, "test only"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forgetTelKey(tc.dir) })
	telSeedCache(t, s)
	if len(loadTelCache(s.tel.dir).Dialogs()) != 1 {
		t.Fatal("clearing while locked prevented later cache writes")
	}
}

func TestTelAccountNotificationBaselines(t *testing.T) {
	s := newTelTestServer(t)
	const id = "0000000000000001"
	if err := s.editTelAccounts(func([]telAccount) ([]telAccount, error) { return []telAccount{{ID: id}}, nil }); err != nil {
		t.Fatal(err)
	}
	second := s.telAccountHub(id)
	var counts []int
	s.SetNewMessageHandler(func(n int) { counts = append(counts, n) })
	s.tel.noteUnread(40)
	second.noteUnread(2)
	s.tel.noteUnread(40)
	second.noteUnread(5)
	s.tel.noteUnread(41)
	second.noteUnread(1)
	if !slices.Equal(counts, []int{3, 1}) {
		t.Fatalf("native notification counts = %v, want [3 1]", counts)
	}
}

func TestTelWatchAfterPartialDialogResync(t *testing.T) {
	s := newTelTestServer(t)
	var count int
	s.SetNewMessageHandler(func(n int) { count += n })
	st := tgbridge.UpdateState{Pts: 12, Date: 100, Unread: 50}
	s.tel.applyDialogResync(&tgbridge.DialogPage{Dialogs: []tgbridge.Dialog{{Peer: tgbridge.Peer{Kind: "user", ID: 1}, Unread: 2}}}, st)
	s.tel.noteUnread(51)
	if count != 1 {
		t.Fatalf("native notification claimed %d arrivals after one new message", count)
	}
}
