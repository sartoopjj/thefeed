package web

import (
	"net/http"

	"github.com/sartoopjj/thefeed/internal/client"
)

func telQueryBudget(mode string) int {
	if n, ok := chatBudgetPresets[mode]; ok {
		return n
	}
	return client.MTProtoAuto
}

// Return both settings from the same disk snapshot on frequent info polls.
func (h *telHub) querySettings() (bool, string) {
	var watch *bool
	var mode string
	if h.accountID != "" {
		a, _ := h.s.findTelAccount(h.accountID)
		watch, mode = a.Watch, a.QuerySize
	} else {
		pl, err := h.s.loadProfiles()
		if err != nil {
			return false, "auto"
		}
		watch, mode = pl.TelWatch, pl.TelQuerySize
	}
	if telQueryBudget(mode) == client.MTProtoAuto {
		mode = "auto"
	}
	return watch == nil || *watch, mode
}

func (h *telHub) setQuerySize(mode string) error {
	if h.accountID != "" {
		return h.editAccount(func(a *telAccount) { a.QuerySize = mode })
	}
	h.s.profilesMu.Lock()
	defer h.s.profilesMu.Unlock()
	pl, err := h.s.loadProfilesExisting()
	if err != nil {
		return err
	}
	if pl == nil {
		pl = &ProfileList{}
	}
	pl.TelQuerySize = mode
	return h.s.saveProfiles(pl)
}

// Take effect at the next connect. Never tear down a live transfer or
// silently move the current session to a different manual policy.
func (s *Server) handleTelQuerySize(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if s.telDecode(r, &req) != nil || (req.Mode != "auto" && telQueryBudget(req.Mode) == client.MTProtoAuto) {
		http.Error(w, "invalid query size", 400)
		return
	}
	if err := h.setQuerySize(req.Mode); err != nil {
		http.Error(w, "unable to save query size", 500)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "mode": req.Mode})
}
