package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/gotd/td/session"
)

type backupTelegramAccount struct {
	Account       telAccount `json:"account"`
	Session       []byte     `json:"session,omitempty"`
	SessionDigest []byte     `json:"sessionDigest,omitempty"`
	Cache         []byte     `json:"cache,omitempty"`
}

// The auth key is stable across normal session saves (the salt and
// server configuration are not). The fingerprint stays inside the backup.
func telegramSessionDigest(raw []byte) ([32]byte, error) {
	var saved struct {
		Version int
		Data    session.Data
	}
	if err := json.Unmarshal(raw, &saved); err != nil || saved.Version != 1 || len(saved.Data.AuthKey) != 256 {
		return [32]byte{}, errors.New("invalid Telegram session")
	}
	return sha256.Sum256(saved.Data.AuthKey), nil
}

// Check every selected session before replacing any local account or cache.
func (sec *backupSections) validateTelegramSessions() error {
	if len(sec.Telegram) > 0 {
		if _, err := telegramSessionDigest(sec.Telegram); err != nil {
			return err
		}
	}
	for _, item := range sec.TelegramAccounts {
		if len(item.Session) > 0 {
			if _, err := telegramSessionDigest(item.Session); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) collectTelegramAccounts(ctx context.Context, sessions, caches bool) ([]backupTelegramAccount, error) {
	accounts, err := s.loadTelAccounts()
	if err != nil {
		return nil, err
	}
	var result []backupTelegramAccount
	for _, account := range accounts {
		if !account.Authorized {
			continue
		}
		h := s.telAccountHub(account.ID)
		if h == nil {
			continue
		}
		h.sessMu.Lock()
		key, err := h.sessionFile().LoadSession(ctx)
		gen := h.signOuts
		h.sessMu.Unlock()
		if errors.Is(err, session.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		item := backupTelegramAccount{Account: account}
		if sessions {
			item.Session = key
		} else {
			item.Account = telAccount{ID: account.ID}
		}
		if caches {
			item.Cache, _ = h.store().export()
			digest, err := telegramSessionDigest(key)
			if err != nil {
				return nil, err
			}
			item.SessionDigest = digest[:]
		}
		h.sessMu.Lock()
		unchanged := gen == h.signOuts
		h.sessMu.Unlock()
		if !unchanged {
			return nil, errTelAccountGone
		}
		if len(item.Session) > 0 || len(item.Cache) > 0 {
			result = append(result, item)
		}
	}
	return result, nil
}

// Give a restored session its own account ID so an existing login and its
// cache cannot be overwritten by an older copy of the account list.
func (s *Server) restoreTelegramAccounts(ctx context.Context, items []backupTelegramAccount, sessions, caches bool) (int, error) {
	if len(items) == 0 || (!sessions && !caches) {
		return 0, nil
	}
	accounts, err := s.loadTelAccounts()
	if err != nil {
		return 0, err
	}
	existing := make(map[[32]byte]*telHub)
	hubs := []*telHub{s.tel}
	for _, a := range accounts {
		hubs = append(hubs, s.telAccountHub(a.ID))
	}
	for _, h := range hubs {
		if h == nil {
			continue
		}
		raw, e := h.sessionFile().LoadSession(ctx)
		if e != nil {
			continue
		}
		if digest, e := telegramSessionDigest(raw); e == nil {
			existing[digest] = h
		}
	}
	skipped := 0
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		restoreSession := sessions && len(item.Session) > 0
		restoreCache := caches && len(item.Cache) > 0
		if !restoreSession && !restoreCache {
			continue
		}
		var digest [32]byte
		if restoreSession {
			digest, err = telegramSessionDigest(item.Session)
			if err != nil {
				return skipped, err
			}
		} else if len(item.SessionDigest) == len(digest) {
			copy(digest[:], item.SessionDigest)
		} else {
			skipped++
			continue
		}
		if restoreCache && !bytes.Equal(digest[:], item.SessionDigest) {
			skipped++
			restoreCache = false
		}
		if h := existing[digest]; h != nil {
			if restoreCache {
				h.sessMu.Lock()
				current, e := h.sessionFile().LoadSession(ctx)
				currentDigest, valid := telegramSessionDigest(current)
				if e == nil && valid == nil && currentDigest == digest {
					h.store().importFrom(item.Cache)
				} else {
					skipped++
				}
				h.sessMu.Unlock()
			}
			continue
		}
		if !restoreSession {
			if restoreCache {
				skipped++
			}
			continue
		}
		account := item.Account
		account.ID = generateID()
		h := &telHub{s: s, dir: filepath.Join(s.telDir(), "accounts", account.ID), accountID: account.ID}
		if err := h.sessionFile().StoreSession(ctx, item.Session); err != nil {
			return skipped, err
		}
		if restoreCache {
			h.store().importFrom(item.Cache)
		}
		if err := s.editTelAccounts(func(accounts []telAccount) ([]telAccount, error) { return append(accounts, account), nil }); err != nil {
			_ = os.Remove(filepath.Join(h.dir, "session.json"))
			_ = os.Remove(telCachePath(h.dir))
			return skipped, err
		}
		existing[digest] = s.telAccountHub(account.ID)
	}
	return skipped, nil
}
