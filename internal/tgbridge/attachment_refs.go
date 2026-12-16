package tgbridge

import (
	"time"

	"github.com/gotd/td/tg"
)

// Keep references from one live history page in the active connection only.
type attachmentRefs struct {
	cursor         UpdateState
	channelPTS     int
	peerKey        string
	allowed        bool
	files          map[attachmentRefKey]*Attachment
	historyStarted time.Time
}

type attachmentRefKey struct {
	msg   int
	slide int64
}

func sameAttachmentCursor(a, b UpdateState) bool {
	return a.Known() && b.Known() && a.Pts == b.Pts && a.Qts == b.Qts && a.Seq == b.Seq
}

func (b *Bridge) rememberAttachmentRefs(api *tg.Client, cursor UpdateState, generation uint64, started time.Time, res tg.MessagesMessagesClass, peer Peer) {
	list, ok := res.AsModified()
	if !ok {
		return
	}
	key := mappedPeerKey(peer)
	var channelPTS int
	var allowed bool
	var policyErr error
	switch {
	case peer.ChannelBased():
		if page, ok := res.(*tg.MessagesChannelMessages); ok {
			channelPTS = page.Pts
		}
		policyErr = attachmentChatPolicy(list.GetChats(), peer)
	case peer.Kind == PeerGroup:
		policyErr = attachmentChatPolicy(list.GetChats(), peer)
	}
	if peer.Protected || policyErr == ErrAttachmentUnavailable {
		b.invalidateAttachmentPeer(api, key)
		return
	}
	allowed = (peer.ChannelBased() || peer.Kind == PeerGroup) && policyErr == nil

	// Content protection for the whole private chat applies between two
	// users. Only Telegram's user entity can identify Saved Messages or a bot.
	var selfID int64
	for _, raw := range list.GetUsers() {
		u, ok := raw.(*tg.User)
		if !ok || u.Min {
			continue
		}
		if u.Self {
			selfID = u.ID
		}
		if u.ID == peer.ID &&
			((peer.Kind == PeerUser && u.Self) || (peer.Kind == PeerBot && u.Bot)) {
			allowed = true
		}
	}
	files := make(map[attachmentRefKey]*Attachment)
	remember := func(key attachmentRefKey, a *Attachment) {
		if a != nil {
			loc, ok := a.location.(interface{ GetFileReference() []byte })
			if ok && len(loc.GetFileReference()) > 0 {
				files[key] = a
			}
		}
	}
	for _, raw := range list.GetMessages() {
		m, ok := raw.(*tg.Message)
		if !ok || peerKey(m.PeerID) != key {
			continue
		}
		remember(attachmentRefKey{msg: m.ID}, messageFile(m))
		if attachmentMessageAllowed(m) {
			slides, _ := richSlideshow(m)
			for _, slide := range slides {
				remember(attachmentRefKey{msg: m.ID, slide: slide.photo.ID}, photoFile(slide.photo, m.EditDate))
			}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.api != api || b.attachmentGeneration != generation {
		return
	}
	if selfID != 0 {
		b.selfID = selfID
	}
	if peer.ChannelBased() {
		if channelPTS == 0 {
			return
		}
	} else if (cursor.Known() || b.attachmentCursor.Known()) && !sameAttachmentCursor(b.attachmentCursor, cursor) {
		return
	}
	previous := &b.attachmentRefs
	if previous.peerKey == key && previous.channelPTS != channelPTS {
		if previous.channelPTS > channelPTS {
			return
		}
		b.attachmentRefs = attachmentRefs{}
		b.attachmentGeneration++
	}
	if len(list.GetMessages()) == 0 {
		// An empty incremental history page is not a new verification of
		// previously cached media. A changed channel cursor invalidates it.
		return
	}
	b.attachmentRefs = attachmentRefs{cursor: cursor, channelPTS: channelPTS, peerKey: key, allowed: allowed, files: files, historyStarted: started}
}

func (b *Bridge) cachedAttachmentRef(api *tg.Client, peer Peer, key attachmentRefKey) *Attachment {
	b.mu.Lock()
	defer b.mu.Unlock()
	refs := &b.attachmentRefs
	if b.api != api || peer.Protected || !refs.allowed || mappedPeerKey(peer) != refs.peerKey {
		return nil
	}
	return refs.files[key]
}

func (b *Bridge) applyAttachmentPolicy(api *tg.Client, peer Peer, policyStarted time.Time, allowed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	refs := &b.attachmentRefs
	if b.api != api || refs.peerKey != mappedPeerKey(peer) {
		return
	}
	if !allowed {
		b.attachmentRefs = attachmentRefs{}
		b.attachmentGeneration++
	} else if !policyStarted.Before(refs.historyStarted) {
		refs.allowed = true
	}
}

func (b *Bridge) forgetAttachmentRef(api *tg.Client, key attachmentRefKey, file *Attachment) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.api == api && b.attachmentRefs.files[key] == file {
		delete(b.attachmentRefs.files, key)
	}
}

func (b *Bridge) invalidateAttachmentPeer(api *tg.Client, key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.api == api {
		b.attachmentGeneration++
		if b.attachmentRefs.peerKey == key {
			b.attachmentRefs = attachmentRefs{}
		}
	}
}

// Drop the page when a channel update, message edit, deletion, or resync
// invalidates its snapshot. The account watcher already supplies these.
func (b *Bridge) invalidateAttachmentChanges(api *tg.Client, changes *Changes) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.api != api || changes == nil {
		return
	}
	if len(changes.New)+len(changes.Deleted)+len(changes.Channels)+len(changes.Gone) > 0 || changes.Resync {
		b.attachmentGeneration++
	}
	refs := &b.attachmentRefs
	if changes.Resync {
		b.attachmentRefs = attachmentRefs{}
		return
	}
	for _, rows := range [][]Peer{changes.Channels, changes.Gone} {
		for _, peer := range rows {
			if mappedPeerKey(peer) == refs.peerKey {
				b.attachmentRefs = attachmentRefs{}
				return
			}
		}
	}
	for _, group := range changes.New {
		if mappedPeerKey(group.Peer) == refs.peerKey {
			b.attachmentRefs = attachmentRefs{}
			return
		}
	}
	for _, del := range changes.Deleted {
		if (del.ChannelID == 0 && refs.channelPTS == 0) || (del.ChannelID != 0 && refs.peerKey == "h"+itoa64(del.ChannelID)) {
			b.attachmentRefs = attachmentRefs{}
			return
		}
	}
}
