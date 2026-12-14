package tgbridge

import (
	"context"
	"errors"

	"github.com/gotd/td/tg"
)

// ChannelDeletes checks the channel's own message box. A zero next cursor
// means Telegram can no longer replay this gap.
func (b *Bridge) ChannelDeletes(ctx context.Context, peer Peer, pts int) (deleted []int, next int, err error) {
	_, api, err := b.snapshot()
	if err != nil {
		return nil, 0, err
	}
	reply, err := api.UpdatesGetChannelDifference(ctx, &tg.UpdatesGetChannelDifferenceRequest{
		Channel: &tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.AccessHash},
		Filter:  &tg.ChannelMessagesFilterEmpty{},
		Pts:     pts,
		Limit:   100,
		Force:   true,
	})
	if err != nil {
		return nil, 0, err
	}
	switch d := reply.(type) {
	case *tg.UpdatesChannelDifferenceEmpty:
		return nil, d.Pts, nil
	case *tg.UpdatesChannelDifferenceTooLong:
		return nil, 0, nil
	case *tg.UpdatesChannelDifference:
		for _, update := range d.OtherUpdates {
			if u, ok := update.(*tg.UpdateDeleteChannelMessages); ok && u.ChannelID == peer.ID {
				deleted = append(deleted, u.Messages...)
			}
		}
		if len(deleted) > 0 {
			b.invalidateAttachmentPeer(api, mappedPeerKey(peer))
		}
		return deleted, d.Pts, nil
	}
	return nil, 0, errors.New("tgbridge: unexpected channel difference")
}

// MissingChannelMessages checks only previously cached IDs when there is no
// replayable cursor. An explicit placeholder is evidence of removal.
func (b *Bridge) MissingChannelMessages(ctx context.Context, peer Peer, ids []int) ([]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	_, api, err := b.snapshot()
	if err != nil {
		return nil, err
	}
	wanted := make(map[int]bool, len(ids))
	in := make([]tg.InputMessageClass, 0, len(ids))
	for _, id := range ids {
		wanted[id] = true
		in = append(in, &tg.InputMessageID{ID: id})
	}
	reply, err := api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.AccessHash},
		ID:      in,
	})
	if err != nil {
		return nil, err
	}
	res, ok := reply.AsModified()
	if !ok {
		return nil, errors.New("tgbridge: unexpected channel messages reply")
	}
	var missing []int
	for _, m := range res.GetMessages() {
		if empty, ok := m.(*tg.MessageEmpty); ok && wanted[empty.ID] {
			missing = append(missing, empty.ID)
		}
	}
	if len(missing) > 0 {
		b.invalidateAttachmentPeer(api, mappedPeerKey(peer))
	}
	return missing, nil
}
