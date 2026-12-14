package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTelQuerySizeIsolation(t *testing.T) {
	s := newTelTestServer(t)
	add := httptest.NewRecorder()
	s.handleTelAccounts(add, httptest.NewRequest(http.MethodPost, "/api/tel/accounts", strings.NewReader("{}")))
	var created struct{ ID string }
	if json.Unmarshal(add.Body.Bytes(), &created) != nil || created.ID == "" {
		t.Fatal("account creation")
	}
	check := func(id, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/tel/info", nil)
		req.Header.Set(telAccountHeader, id)
		rec := httptest.NewRecorder()
		s.handleTelInfo(rec, req)
		var info struct{ QuerySize string }
		if json.Unmarshal(rec.Body.Bytes(), &info) != nil || info.QuerySize != want {
			t.Errorf("mode %q want %q", info.QuerySize, want)
		}
	}
	set := func(id, mode string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/tel/query-size", strings.NewReader(`{"mode":"`+mode+`"}`))
		req.Header.Set(telAccountHeader, id)
		rec := httptest.NewRecorder()
		s.handleTelQuerySize(rec, req)
		if rec.Code != want {
			t.Fatal(rec.Code)
		}
	}
	check("", "auto")
	check(created.ID, "auto")
	set("", "wide", 200)
	set(created.ID, "compact", 200)
	set("", "bad", 400)
	set("", "", 400)
	set("bad-account", "standard", 404)
	check("", "wide")
	check(created.ID, "compact")
	set("", "standard", 200)
	check("", "standard")
	set("", "auto", 200)
	check("", "auto")
	check(created.ID, "compact")
}
