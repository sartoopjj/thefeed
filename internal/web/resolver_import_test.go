package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResolverImports(t *testing.T) {
	s := newTestServerWithProfiles(t, &ProfileList{
		Active: "main", Profiles: []Profile{{ID: "other"}},
		SelectedList: "Home", ActiveLists: []ActiveList{{Name: "Home", Resolvers: []string{"192.0.2.1"}}},
	})
	post := func(handler http.HandlerFunc, body string, added, count int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
		var got struct {
			OK           bool
			Added, Count int
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.OK || got.Added != added || got.Count != count {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	post(s.handleResolverListAdd, `{"name":"Home","resolvers":["192.0.2.1:53"," 192.0.2.2 ","192.0.2.2:53",""]}`, 1, 2)
	if bank := loadProfilesT(t, s).ResolverBank; strings.Join(bank, ",") != "192.0.2.1:53,192.0.2.2:53" {
		t.Fatal(bank)
	}
	post(s.handleResolverBank, `{"resolvers":["2001:db8::1","[2001:db8::1]:53"]}`, 1, 3)
	post(s.handleScannerApply, `{"destination":"bank","mode":"overwrite","listName":"Unexpected","resolvers":["192.0.2.3"]}`, 1, 4)
	pl := loadProfilesT(t, s)
	if len(pl.ActiveLists) != 1 || pl.SelectedList != "Home" || len(pl.ActiveLists[0].Resolvers) != 2 {
		t.Fatal(pl.ActiveLists)
	}
	post(s.handleScannerApply, `{"destination":"list","profileId":"other","listName":"Home","mode":"overwrite","resolvers":["192.0.2.4","192.0.2.4:53"]}`, 1, 1)
	pl = loadProfilesT(t, s)
	if len(pl.ResolverBank) != 5 || strings.Join(pl.ActiveLists[0].Resolvers, ",") != "192.0.2.4:53" {
		t.Fatal(pl.ResolverBank, pl.ActiveLists)
	}
}

func TestResolverImportsCreateList(t *testing.T) {
	s := newTestServerWithProfiles(t, &ProfileList{})
	w := httptest.NewRecorder()
	s.handleResolverLists(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"Lab","resolvers":["192.0.2.5","192.0.2.5:53"]}`)))
	pl := loadProfilesT(t, s)
	if w.Code != 200 || len(pl.ActiveLists) != 1 || len(pl.ActiveLists[0].Resolvers) != 1 || strings.Join(pl.ResolverBank, ",") != "192.0.2.5:53" {
		t.Fatal(w.Body.String(), pl.ActiveLists, pl.ResolverBank)
	}
	w = httptest.NewRecorder()
	s.handleResolverListAdd(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"Lab","resolvers":[" ","192.0.2.999","192.0.2.5:65536"]}`)))
	if w.Code != 400 || len(loadProfilesT(t, s).ResolverBank) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestResolverImportsParallel(t *testing.T) {
	s := newTestServerWithProfiles(t, &ProfileList{Active: "main", Profiles: []Profile{{ID: "other"}}, ActiveLists: []ActiveList{{Name: "Lab"}}})
	start := make(chan struct{})
	done := make(chan int, 24)
	for i := 1; i <= 24; i++ {
		go func(i int) {
			<-start
			w := httptest.NewRecorder()
			h := []http.HandlerFunc{s.handleResolverBank, s.handleResolverListAdd, s.handleScannerApply}[i%3]
			h(w, httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"name":"Lab","destination":"list","profileId":"other","listName":"Lab","resolvers":["192.0.2.%d"]}`, i))))
			done <- w.Code
		}(i)
	}
	close(start)
	failures := 0
	for i := 0; i < 24; i++ {
		if <-done != 200 {
			failures++
		}
	}
	pl := loadProfilesT(t, s)
	if failures != 0 || len(pl.ResolverBank) != 24 || len(pl.ActiveLists[0].Resolvers) != 16 {
		t.Fatalf("failures=%d bank=%d list=%d", failures, len(pl.ResolverBank), len(pl.ActiveLists[0].Resolvers))
	}
}

func TestResolverImportsSelection(t *testing.T) {
	s := newTestServerWithProfiles(t, &ProfileList{Active: "main", Profiles: []Profile{{ID: "other"}}, SelectedList: "Home", ActiveLists: []ActiveList{{Name: "Home"}, {Name: "Lab"}}})
	for _, tc := range []struct {
		fields, selected string
		code             int
	}{
		{`"destination":"list","listName":" "`, "Home", 400},
		{`"destination":"list","listName":"Lab"`, "Home", 200},
		{`"listName":"Lab"`, "Lab", 200},
	} {
		w := httptest.NewRecorder()
		s.handleScannerApply(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"profileId":"other","resolvers":["192.0.2.1"],`+tc.fields+`}`)))
		if got := loadProfilesT(t, s).SelectedList; got != tc.selected || w.Code != tc.code {
			t.Errorf("%s: selected=%s status=%d", tc.fields, got, w.Code)
		}
	}
}

func TestResolverImportsRemoval(t *testing.T) {
	entries := []string{"192.0.2.1:53", "192.0.2.2", "192.0.2.2:53"}
	s := newTestServerWithProfiles(t, &ProfileList{ResolverBank: entries, ActiveLists: []ActiveList{{Name: "Lab", Resolvers: entries}}})
	w := httptest.NewRecorder()
	s.handleResolverListRemove(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"Lab","resolvers":["192.0.2.1"]}`)))
	if got := loadProfilesT(t, s).ActiveLists[0].Resolvers; strings.Join(got, ",") != "192.0.2.2:53" || !strings.Contains(w.Body.String(), `"removed":1`) {
		t.Error(got, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.handleResolverBank(w, httptest.NewRequest("DELETE", "/", strings.NewReader(`{"addrs":["192.0.2.2"]}`)))
	pl := loadProfilesT(t, s)
	if len(pl.ResolverBank) != 1 || len(pl.ActiveLists[0].Resolvers) != 0 {
		t.Error(pl.ResolverBank, pl.ActiveLists)
	}
}

func TestResolverImportsInactiveOnActiveProfile(t *testing.T) {
	s := newTestServerWithProfiles(t, &ProfileList{Active: "main", Profiles: []Profile{{ID: "main"}}, SelectedList: "Home", ActiveLists: []ActiveList{{Name: "Home"}}})
	w := httptest.NewRecorder()
	s.handleScannerApply(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"destination":"list","listName":"Lab","resolvers":["192.0.2.1"]}`)))
	pl := loadProfilesT(t, s)
	lab := findList(pl, "Lab")
	if w.Code != 200 || pl.SelectedList != "Home" || lab == nil || len(lab.Resolvers) != 1 || len(pl.ResolverBank) != 1 {
		t.Fatal(w.Code, w.Body.String(), pl.SelectedList, lab)
	}
}

func TestResolverImportsCleanupCounts(t *testing.T) {
	entries := []string{"192.0.2.1", "192.0.2.1:53", "192.0.2.2"}
	s := newTestServerWithProfiles(t, &ProfileList{ResolverBank: entries, ResolverScores: map[string]*SavedResolverScore{"192.0.2.1": {Success: 100, TotalMs: 100}}, ActiveLists: []ActiveList{{Name: "Lab", Resolvers: []string{"192.0.2.2:53"}}}})
	for _, dry := range []bool{true, false} {
		w := httptest.NewRecorder()
		s.handleResolverBankCleanup(w, httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"minScore":0.3,"dryRun":%t}`, dry))))
		var got struct{ Removed, Remaining int }
		if json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Removed != 1 || got.Remaining != 1 {
			t.Fatal(w.Body.String())
		}
		pl := loadProfilesT(t, s)
		if dry && len(pl.ResolverBank) != 3 || !dry && (len(pl.ActiveLists[0].Resolvers) != 0 || len(pl.ResolverBank) != 1) {
			t.Fatal(pl.ResolverBank, pl.ActiveLists)
		}
	}
}
