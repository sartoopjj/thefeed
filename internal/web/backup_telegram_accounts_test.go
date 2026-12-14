package web

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/gotd/td/session"
	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelegramAdditionalAccountBackup(t *testing.T) {
	ctx := t.Context()
	s, dst := newTelTestServer(t), newTelTestServer(t)
	account := telAccount{ID: generateID(), Authorized: true, QuerySize: "compact"}
	if err := s.editTelAccounts(func(_ []telAccount) ([]telAccount, error) { return []telAccount{account}, nil }); err != nil {
		t.Fatal(err)
	}
	h := s.telAccountHub(account.ID)
	key := bytes.Repeat([]byte{7}, 256)
	raw, err := json.Marshal(struct {
		Version int
		Data    session.Data
	}{1, session.Data{AuthKey: key}})
	if err != nil {
		t.Fatal(err)
	}
	if err = h.sessionFile().StoreSession(ctx, raw); err != nil {
		t.Fatal(err)
	}
	h.store().PutDialogs([]tgbridge.Dialog{{Peer: tgbridge.Peer{Kind: tgbridge.PeerUser, ID: 42, Title: "Fixture"}}})
	all, err := s.collectTelegramAccounts(ctx, true, true)
	if err != nil || len(all) != 1 || len(all[0].Cache) == 0 || !bytes.Equal(all[0].Session, raw) {
		t.Fatal("missing session or cache", err)
	}
	cached, err := s.collectTelegramAccounts(ctx, false, true)
	if err != nil || len(cached) != 1 || len(cached[0].Session) != 0 {
		t.Fatal("cache-only export included session", err)
	}
	if skipped, err := dst.restoreTelegramAccounts(ctx, cached, false, true); err != nil || skipped != 1 {
		t.Fatal(skipped, err)
	}
	for range 2 {
		if skipped, err := dst.restoreTelegramAccounts(ctx, all, true, true); err != nil || skipped != 0 {
			t.Fatal(skipped, err)
		}
	}
	extra, err := dst.loadTelAccounts()
	if err != nil || len(extra) != 1 || extra[0].QuerySize != "compact" {
		t.Fatal("incorrect account list", err)
	}
	dest := dst.telAccountHub(extra[0].ID)
	got, err := dest.sessionFile().LoadSession(ctx)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("session did not round-trip", err)
	}
	cache, err := dest.store().export()
	if err != nil || !bytes.Equal(cache, all[0].Cache) {
		t.Fatal("cache did not round-trip", err)
	}
}
