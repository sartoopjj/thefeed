package web

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
)

const telAccountHeader = "X-Tel-Account"

type telIdentity struct {
	Name     string `json:"name,omitempty"`
	Username string `json:"username,omitempty"`
}

func (h *telHub) rememberIdentity(identity telIdentity, gen uint64) {
	c := h.store()
	c.mu.Lock()
	defer c.mu.Unlock()
	if h.wipes.Load() == gen && c.data.Identity != identity {
		c.data.Identity = identity
		c.saveLocked()
	}
}

func (h *telHub) identity() *telIdentity {
	if !h.wasAuthorized() {
		return nil
	}
	c := h.store()
	c.mu.Lock()
	defer c.mu.Unlock()
	identity := c.data.Identity
	if identity == (telIdentity{}) {
		return nil
	}
	return &identity
}

type telAccount struct {
	ID           string              `json:"id"`
	APIID        int                 `json:"apiId,omitempty"`
	APIHash      string              `json:"apiHash,omitempty"`
	Authorized   bool                `json:"authorized,omitempty"`
	LastServer   string              `json:"lastServer,omitempty"`
	Watch        *bool               `json:"watch,omitempty"`
	QuerySize    string              `json:"querySize,omitempty"`
	PhotoQuality *telPhotoPreference `json:"photoQuality,omitempty"`
}

func (s *Server) telAccountsPath() string {
	return filepath.Join(s.telDir(), "accounts.json")
}

func (s *Server) loadTelAccounts() ([]telAccount, error) {
	data, err := os.ReadFile(s.telAccountsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var accounts []telAccount
	err = json.Unmarshal(data, &accounts)
	return accounts, err
}

// editTelAccounts serializes metadata updates from concurrent Telegram calls.
func (s *Server) editTelAccounts(edit func([]telAccount) ([]telAccount, error)) error {
	s.telAccountsMu.Lock()
	defer s.telAccountsMu.Unlock()
	accounts, err := s.loadTelAccounts()
	if err != nil {
		return err
	}
	accounts, err = edit(accounts)
	if err != nil {
		return err
	}
	data, err := json.Marshal(accounts)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.telDir(), 0700); err != nil {
		return err
	}
	path := s.telAccountsPath()
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (s *Server) findTelAccount(id string) (telAccount, bool) {
	accounts, err := s.loadTelAccounts()
	if err == nil {
		for _, account := range accounts {
			if account.ID == id {
				return account, true
			}
		}
	}
	return telAccount{}, false
}

func (h *telHub) editAccount(edit func(*telAccount)) error {
	return h.s.editTelAccounts(func(accounts []telAccount) ([]telAccount, error) {
		for i := range accounts {
			if accounts[i].ID == h.accountID {
				edit(&accounts[i])
				return accounts, nil
			}
		}
		return nil, errors.New("Telegram account not found")
	})
}

func (s *Server) telAccountHub(id string) *telHub {
	if id == "" || id == "primary" {
		return s.tel
	}
	if len(id) != 16 {
		return nil
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil
	}
	s.telAccountsMu.Lock()
	defer s.telAccountsMu.Unlock()
	if h := s.telHubs[id]; h != nil {
		return h
	}
	if _, ok := s.findTelAccount(id); !ok {
		return nil
	}
	h := &telHub{s: s, dir: filepath.Join(s.telDir(), "accounts", id), accountID: id}
	h.reset(s.telAccountsCtx)
	if s.telHubs == nil {
		s.telHubs = make(map[string]*telHub)
	}
	s.telHubs[id] = h
	return h
}

func (s *Server) resetTelHubs(ctx context.Context) {
	s.telAccountsMu.Lock()
	s.telAccountsCtx = ctx
	hubs := make([]*telHub, 0, len(s.telHubs))
	for _, h := range s.telHubs {
		hubs = append(hubs, h)
	}
	s.telAccountsMu.Unlock()
	s.tel.reset(ctx)
	for _, h := range hubs {
		h.reset(ctx)
	}
	// A cold start has no hubs yet. Restore watched sessions even when the
	// WebView stays suspended and never requests the account list.
	if ctx != nil {
		accounts, err := s.loadTelAccounts()
		if err != nil {
			s.addLog("Could not restore Telegram account watchers: " + err.Error())
			return
		}
		for _, a := range accounts {
			if a.Authorized && (a.Watch == nil || *a.Watch) {
				s.telAccountHub(a.ID)
			}
		}
	}
}

func (s *Server) handleTelAccounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		if s.tel == nil {
			http.Error(w, "telegram bridge not available", http.StatusNotFound)
			return
		}
		accounts, err := s.loadTelAccounts()
		if err != nil {
			http.Error(w, "could not load Telegram accounts", http.StatusInternalServerError)
			return
		}
		type entry struct {
			ID         string       `json:"id"`
			Authorized bool         `json:"authorized"`
			Identity   *telIdentity `json:"identity,omitempty"`
		}
		list := make([]entry, 0, len(accounts)+1)
		if s.tel.wasAuthorized() {
			list = append(list, entry{ID: "primary", Authorized: true, Identity: s.tel.identity()})
		}
		for _, a := range accounts {
			if !a.Authorized {
				continue
			}
			if h := s.telAccountHub(a.ID); h != nil && h.wasAuthorized() {
				list = append(list, entry{ID: a.ID, Authorized: true, Identity: h.identity()})
			}
		}
		writeJSON(w, map[string]any{"accounts": list})
	case http.MethodPost:
		h := s.telHubOrFail(w, r)
		if h == nil {
			return
		}
		// Old clients may still send a label. Telegram's identity is the
		// display name once the new account is authorized.
		if err := s.telDecode(r, &struct{}{}); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		a := telAccount{ID: generateID()}
		id, hash, bundled := h.apiCredentials()
		if !bundled {
			a.APIID, a.APIHash = id, hash
		}
		if err := s.editTelAccounts(func(accounts []telAccount) ([]telAccount, error) {
			return append(accounts, a), nil
		}); err != nil {
			http.Error(w, "could not add Telegram account", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]string{"id": a.ID})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) clearTelCaches() error {
	if s.tel == nil {
		return nil
	}
	accounts, err := s.loadTelAccounts()
	if err != nil {
		return err
	}
	if err := s.tel.clearCache(); err != nil {
		return err
	}
	for _, a := range accounts {
		if h := s.telAccountHub(a.ID); h != nil {
			if err := h.clearCache(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) telCacheSize() (int64, error) {
	accounts, err := s.loadTelAccounts()
	if err != nil {
		return 0, err
	}
	cacheSize := func(dir string) int64 {
		path := telCachePath(dir)
		return fileSize(path) + telAttachmentSize(path)
	}
	size := cacheSize(s.tel.dir)
	for _, a := range accounts {
		if len(a.ID) != 16 {
			continue
		}
		if _, err := hex.DecodeString(a.ID); err == nil {
			size += cacheSize(filepath.Join(s.telDir(), "accounts", a.ID))
		}
	}
	return size, nil
}

func (h *telHub) broadcastBlockUpdate() {
	event := "tel-blocks"
	if h.accountID != "" {
		event += ":" + h.accountID
	}
	h.s.broadcast("event: update\ndata: " + strconv.Quote(event) + "\n\n")
}

// applyAuthStatus rejects late replies, including an unregistered key error
// from an old session that would otherwise wipe a subsequent login.
func (h *telHub) applyAuthStatus(gen uint64, authorized, unregistered bool) bool {
	return h.applySessionResult(gen, func() {
		if unregistered {
			_ = h.wipeSessionLocked()
		} else {
			h.rememberAuthorized(authorized)
		}
	})
}

// Logout can race the gap between a successful RPC and committing its result.
// Only serialize local writes with session wipes, never a network call.
func (h *telHub) applySessionResult(gen uint64, commit func()) bool {
	h.authMu.Lock()
	defer h.authMu.Unlock()
	if gen != h.wipes.Load() {
		return false
	}
	commit()
	return true
}
