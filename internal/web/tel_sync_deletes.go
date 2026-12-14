package web

import (
	"context"
	"encoding/json"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func (c *telCache) channelDeleteCursor(key string) (int, []int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.data.Threads[key]
	if t.ChannelPTS != 0 {
		return t.ChannelPTS, nil
	}
	ids := make([]int, 0, len(t.Msgs))
	for _, m := range t.Msgs {
		ids = append(ids, m.ID)
	}
	return 0, ids
}

type telChannelDeleteReader interface {
	ChannelDeletes(context.Context, tgbridge.Peer, int) ([]int, int, error)
	MissingChannelMessages(context.Context, tgbridge.Peer, []int) ([]int, error)
}

func (h *telHub) syncChannelDeletes(ctx context.Context, b telChannelDeleteReader, peer tgbridge.Peer, latest int) {
	if latest <= 0 {
		return
	}
	wipes := h.wipes.Load()
	c, key := h.store(), telCacheKey(peer)
	pts, ids := c.channelDeleteCursor(key)
	if latest <= pts {
		return
	}
	var deleted []int
	next := latest
	if pts > 0 {
		var err error
		deleted, next, err = b.ChannelDeletes(ctx, peer, pts)
		if err != nil {
			return
		}
	}
	if next == 0 {
		c.mu.Lock()
		for _, m := range c.data.Threads[key].Msgs {
			ids = append(ids, m.ID)
		}
		c.mu.Unlock()
	}
	if pts == 0 || next == 0 {
		var err error
		deleted, err = b.MissingChannelMessages(ctx, peer, ids)
		if err != nil {
			return
		}
		next = latest
	}
	if ctx.Err() != nil || h.wipes.Load() != wipes {
		return
	}
	if len(deleted) > 0 {
		c.applyDeletes([]tgbridge.Deletion{{ChannelID: peer.ID, IDs: deleted}}, key)
	}
	c.mu.Lock()
	if t := c.data.Threads[key]; next > t.ChannelPTS {
		c.seq++
		t.ChannelPTS = next
		t.Touched = c.seq
		c.data.Threads[key] = t
		c.evictLocked()
		c.saveLocked()
	}
	c.mu.Unlock()
}

// Match channel membership by its Telegram namespace. A forbidden channel can
// omit the forum flag, and a basic group can have the same numeric ID.
func (h *telHub) forgetRemovedDialogs(peers []tgbridge.Peer) []string {
	if len(peers) == 0 {
		return nil
	}
	c := h.store()
	var keys []string
	for _, d := range c.Dialogs() {
		for _, gone := range peers {
			if gone.ID == d.Peer.ID && gone.ChannelBased() == d.Peer.ChannelBased() &&
				(gone.ChannelBased() || gone.Kind == d.Peer.Kind) {
				keys = append(keys, telCacheKey(d.Peer))
				break
			}
		}
	}
	h.forgetDialogKeys(keys)
	return keys
}

func (h *telHub) forgetDialogKeys(keys []string) {
	if h.store().ForgetPeer(keys) > 0 {
		h.broadcastTelRemoval(keys)
	}
}

func (h *telHub) reconcileCompleteDialogs(page *tgbridge.DialogPage) {
	if !page.Complete {
		return
	}
	known := make(map[string]bool, len(page.Dialogs))
	for _, row := range page.Dialogs {
		known[telCacheKey(row.Peer)] = true
	}
	var gone []string
	for _, row := range h.store().Dialogs() {
		key := telCacheKey(row.Peer)
		if !known[key] && (row.Peer.ChannelBased() || row.Peer.Kind == tgbridge.PeerGroup) && !row.Peer.Direct {
			gone = append(gone, key)
		}
	}
	h.forgetDialogKeys(gone)
	page.Gone = gone
}

func (h *telHub) broadcastTelRemoval(keys []string) {
	account := h.accountID
	if account == "" {
		account = "primary"
	}
	event, _ := json.Marshal(struct {
		Account string   `json:"account"`
		Gone    []string `json:"gone,omitempty"`
	}{account, keys})
	h.s.broadcast("event: tel-removal\ndata: " + string(event) + "\n\n")
}
