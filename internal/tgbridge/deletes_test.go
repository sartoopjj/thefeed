package tgbridge

import (
	"reflect"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// Both kinds of delete arrive in a difference, and both must reach the caller:
// the account's own box by id alone, a channel's with the channel named.
func TestDeletesAreHarvested(t *testing.T) {
	h := otherUpdates([]tg.UpdateClass{
		&tg.UpdateDeleteMessages{Messages: []int{4, 5}},
		&tg.UpdateDeleteChannelMessages{ChannelID: 77, Messages: []int{9}},
		&tg.UpdateDeleteMessages{Messages: nil},
	}, nil, nil, NotifyDefaults{})
	want := []Deletion{{IDs: []int{4, 5}}, {ChannelID: 77, IDs: []int{9}}}
	if !reflect.DeepEqual(h.Deleted, want) {
		t.Fatalf("got %+v, want %+v", h.Deleted, want)
	}
}

func TestDifferenceDropsGroupsLeftElsewhere(t *testing.T) {
	h := otherUpdates([]tg.UpdateClass{&tg.UpdateChat{ChatID: 8}}, nil, []tg.ChatClass{
		&tg.Chat{ID: 8, Left: true},
		&tg.ChatForbidden{ID: 9},
		&tg.Chat{ID: 10},
	}, NotifyDefaults{})
	want := []Peer{{Kind: PeerGroup, ID: 8}, {Kind: PeerGroup, ID: 9}}
	if !reflect.DeepEqual(h.Gone, want) {
		t.Fatalf("got %+v, want %+v", h.Gone, want)
	}
}

func TestChannelDeletesUsesIndependentCursor(t *testing.T) {
	b, mock := mockBridge(t)
	mock.ExpectFunc(func(in bin.Encoder) {
		r, ok := in.(*tg.UpdatesGetChannelDifferenceRequest)
		if !ok || r.Pts != 21 || r.Channel.(*tg.InputChannel).ChannelID != 77 {
			t.Fatalf("unexpected route or cursor: %+v", in)
		}
	}).ThenResult(&tg.UpdatesChannelDifference{
		Pts: 23, OtherUpdates: []tg.UpdateClass{
			&tg.UpdateDeleteChannelMessages{ChannelID: 77, Messages: []int{9}},
			&tg.UpdateDeleteChannelMessages{ChannelID: 88, Messages: []int{10}},
		},
	})
	ids, next, err := b.ChannelDeletes(t.Context(), Peer{ID: 77, Kind: PeerChannel}, 21)
	if err != nil || next != 23 || !reflect.DeepEqual(ids, []int{9}) {
		t.Fatalf("ids %v, pts %v, error %v", ids, next, err)
	}
}

func TestMissingChannelMessagesRequiresPlaceholder(t *testing.T) {
	b, mock := mockBridge(t)
	mock.Expect().ThenResult(&tg.MessagesChannelMessages{Messages: []tg.MessageClass{
		&tg.MessageEmpty{ID: 5}, &tg.MessageEmpty{ID: 99},
	}})
	ids, err := b.MissingChannelMessages(t.Context(), Peer{ID: 77, Kind: PeerChannel}, []int{5, 6})
	if err != nil || !reflect.DeepEqual(ids, []int{5}) {
		t.Fatalf("ids %v, error %v", ids, err)
	}
}

// A self-destructing message carries when it goes, so it can be dropped
// locally even if no delete update arrives.
func TestSelfDestructingMessageCarriesItsEnd(t *testing.T) {
	msg := &tg.Message{ID: 3, Date: 1000, Message: "gone soon"}
	msg.SetTTLPeriod(60)
	got, ok := messageFrom(msg, nil)
	if !ok || got.Expires != 1060 {
		t.Fatalf("expires = %d", got.Expires)
	}
	plain, _ := messageFrom(&tg.Message{ID: 4, Date: 1000, Message: "stays"}, nil)
	if plain.Expires != 0 {
		t.Fatalf("an ordinary message expires at %d", plain.Expires)
	}
}

// The deletes a difference carries reach the caller, from a whole difference
// and from a partial one alike.
func TestChangesCarryDeletes(t *testing.T) {
	ups := []tg.UpdateClass{&tg.UpdateDeleteChannelMessages{ChannelID: 77, Messages: []int{9}}}
	for name, diff := range map[string]tg.UpdatesDifferenceClass{
		"difference": &tg.UpdatesDifference{OtherUpdates: ups, State: tg.UpdatesState{Pts: 2, Date: 2}},
		"slice":      &tg.UpdatesDifferenceSlice{OtherUpdates: ups, IntermediateState: tg.UpdatesState{Pts: 2, Date: 2}},
	} {
		b, mock := mockBridge(t)
		b.notifyOK = true
		mock.Expect().ThenResult(diff)
		ch, err := b.Changes(t.Context(), UpdateState{Pts: 1, Date: 1})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := []Deletion{{ChannelID: 77, IDs: []int{9}}}; !reflect.DeepEqual(ch.Deleted, want) {
			t.Errorf("%s: deleted %+v", name, ch.Deleted)
		}
	}
}
