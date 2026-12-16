package web

import (
	"net/http"
	"slices"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

type telPhotoPreference struct {
	ID   string `json:"id"`
	Edge int    `json:"edge"`
}

type telPhotoChoice struct {
	Message string
	MediaID int64
	Quality string
}

func (s *Server) handleTelPhotoQuality(w http.ResponseWriter, r *http.Request) {
	h := s.telHubOrFail(w, r)
	if h == nil {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		telPhotoPreference
		Peer         tgbridge.Peer
		MsgID        int
		MediaID      int64 `json:"mediaId,string"`
		SlideID      int64 `json:"slideId,string"`
		PhotoQuality string
	}
	if s.telDecode(r, &req) != nil || req.ID == "" || !tgbridge.ValidPhotoQuality(req.ID) ||
		req.Edge < 0 || req.Edge > 65535 || req.Peer.ID <= 0 || req.MsgID <= 0 || req.MediaID <= 0 ||
		(req.SlideID != 0 && req.SlideID != req.MediaID) || (req.PhotoQuality != "" && req.PhotoQuality != req.ID) {
		http.Error(w, "invalid photo choice", http.StatusBadRequest)
		return
	}
	// Serialize the choice and the default together when several tabs save.
	h.photoQualityMu.Lock()
	defer h.photoQualityMu.Unlock()
	key := newTelAttachmentEntry(req.Peer, req.MsgID, []telAttachmentVariant{{slide: req.SlideID}}).indexKey()
	if !h.store().setPhotoChoice(telPhotoChoice{Message: key, MediaID: req.MediaID, Quality: req.PhotoQuality}) {
		http.Error(w, "could not save photo choice", http.StatusInternalServerError)
		return
	}
	if err := h.setPhotoPreference(req.telPhotoPreference); err != nil {
		http.Error(w, "could not save photo preference", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (h *telHub) setPhotoPreference(pref telPhotoPreference) error {
	if h.accountID != "" {
		return h.editAccount(func(a *telAccount) { a.PhotoQuality = &pref })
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
	pl.TelPhotoQuality = &pref
	return h.s.saveProfiles(pl)
}

func (c *telCache) setPhotoChoice(choice telPhotoChoice) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	previous := c.data.PhotoChoices
	choices := slices.DeleteFunc(slices.Clone(previous), func(old telPhotoChoice) bool {
		return old.Message == choice.Message
	})
	// Like message history, keep recent choices bounded in the encrypted cache.
	const maxChoices = 300
	if len(choices) >= maxChoices {
		choices = choices[len(choices)-maxChoices+1:]
	}
	c.data.PhotoChoices = append(choices, choice)
	if c.saveLocked() {
		return true
	}
	c.data.PhotoChoices = previous
	return false
}

// Restore honors a manual choice even before it downloads. The preferred
// quality sets the default for photos with no complete cached copy.
func (c *telCache) restorePhotoQuality(peer tgbridge.Peer, id int, mediaID int64, preferred string, slide int64) (string, bool) {
	base := newTelAttachmentEntry(peer, id, []telAttachmentVariant{{slide: slide}}).indexKey()
	c.mu.Lock()
	defer c.mu.Unlock()
	var message *tgbridge.Message
	var qualities []tgbridge.PhotoQuality
	thread := c.data.Threads[telCacheKey(peer)]
	for i := range thread.Msgs {
		m := &thread.Msgs[i]
		if m.ID != id {
			continue
		}
		if slide == 0 && m.MediaID == mediaID {
			message, qualities = m, m.PhotoQualities
		}
		if slide != 0 && slide == mediaID {
			if at := slices.IndexFunc(m.Slides, func(p tgbridge.PhotoSlide) bool { return p.MediaID == slide }); at >= 0 {
				message, qualities = m, m.Slides[at].PhotoQualities
			}
		}
		break
	}
	for _, choice := range c.data.PhotoChoices {
		if choice.Message == base && choice.MediaID == mediaID && tgbridge.ValidPhotoQuality(choice.Quality) &&
			(choice.Quality == "" || len(qualities) == 0 ||
				slices.ContainsFunc(qualities, func(q tgbridge.PhotoQuality) bool { return q.ID == choice.Quality })) {
			return choice.Quality, true
		}
	}
	cached := func(quality string) bool {
		key := base
		if quality != "" {
			key += "/" + quality
		}
		entry, ok := c.data.Attachments[key]
		return ok && !entry.invalid && entry.Info.MediaID == mediaID && entry.Info.MIME == "image/jpeg" &&
			(message == nil || entry.matches(*message))
	}
	if cached(preferred) {
		return preferred, false
	}
	if cached("") {
		return "", false
	}
	for _, quality := range tgbridge.PhotoQualityIDs {
		if cached(string(quality)) {
			return string(quality), false
		}
	}
	return preferred, false
}
