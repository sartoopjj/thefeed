package tgbridge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func TestRichSlideshowProjectionAndPhotoPolicy(t *testing.T) {
	first := &tg.Photo{ID: 9007199254740992, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "s", W: 100, H: 200, Size: 512}}}
	second := &tg.Photo{ID: first.ID + 1, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "s", W: 200, H: 100, Size: 768}}}
	msg := &tg.Message{ID: 14}
	msg.SetRichMessage(tg.RichMessage{
		Photos: []tg.PhotoClass{second, first},
		Blocks: []tg.PageBlockClass{&tg.PageBlockSlideshow{
			Items: []tg.PageBlockClass{
				&tg.PageBlockPhoto{PhotoID: first.ID, Caption: tg.PageCaption{Text: &tg.TextPlain{Text: "First slide"}}},
				&tg.PageBlockPhoto{PhotoID: 91},
				&tg.PageBlockPhoto{PhotoID: second.ID},
			},
			Caption: tg.PageCaption{Text: &tg.TextPlain{Text: "🖼 Shared caption"}},
		}, &tg.PageBlockParagraph{Text: &tg.TextBold{Text: &tg.TextPlain{Text: "Body paragraph"}}}},
	})
	m, _ := messageFrom(msg, nil)
	if len(m.Slides) != 2 || m.Slides[0].MediaID != first.ID || m.Slides[1].MediaID != second.ID ||
		m.Slides[0].Text != "First slide" || m.Slides[0].MediaWidth != 100 || m.Slides[1].MediaSize != 768 {
		t.Fatalf("incorrect slideshow projection: %+v", m.Slides)
	}
	if m.Text != "🖼 Shared caption\n\nBody paragraph" || len(m.Entities) != 1 || m.Entities[0].Offset != 19 {
		t.Fatalf("incorrect body or UTF-16 formatting: %q %+v", m.Text, m.Entities)
	}
	raw, err := json.Marshal(m)
	if err != nil || !strings.Contains(string(raw), `"mediaId":"9007199254740993"`) {
		t.Fatalf("slide ID must retain all bits: %s (%v)", raw, err)
	}
	if file := slideshowFile(msg, second.ID); file == nil || file.MediaID != second.ID || file.Size != 768 ||
		slideshowFile(msg, 91) != nil || messageFile(msg) != nil {
		t.Fatal("only the requested photo in the slideshow may be resolved")
	}
	msg.Noforwards = true
	if slideshowFile(msg, first.ID) != nil {
		t.Fatal("policy allowed a protected slideshow photo")
	}
}

func TestRichSlideshowKeepsLaterBlocks(t *testing.T) {
	msg := &tg.Message{ID: 8}
	var rich tg.RichMessage
	for _, id := range []int64{35, 91} {
		rich.Photos = append(rich.Photos, &tg.Photo{ID: id, Sizes: []tg.PhotoSizeClass{
			&tg.PhotoSize{Type: "s", Size: 512},
		}})
		rich.Blocks = append(rich.Blocks, &tg.PageBlockSlideshow{Items: []tg.PageBlockClass{
			&tg.PageBlockPhoto{PhotoID: id},
		}})
	}
	msg.SetRichMessage(rich)
	m, _ := messageFrom(msg, nil)
	if len(m.Slides) != 2 || m.Slides[0].MediaID != 35 || m.Slides[1].MediaID != 91 {
		t.Fatal("expected photos from both blocks in reading order")
	}
	if file := slideshowFile(msg, 91); file == nil || file.MediaID != 91 {
		t.Fatal("cannot download the second block's photo")
	}
}

func TestAlbumIdentityIsOptionalAndLossless(t *testing.T) {
	msg := &tg.Message{ID: 7}
	msg.SetMedia(&tg.MessageMediaPhoto{})
	plain, _ := messageFrom(msg, nil)
	if plain.AlbumID != "0" {
		t.Fatalf("known ungrouped photo: %+v", plain)
	}
	msg.SetGroupedID(-9007199254740993)
	inAlbum, _ := messageFrom(msg, nil)
	if inAlbum.AlbumID != "-9007199254740993" {
		t.Fatalf("group identity was lost: %+v", inAlbum)
	}
}

func TestSlideshowReferencesAreScopedToMessageAndPhoto(t *testing.T) {
	b := NewBridge()
	b.api = &tg.Client{}
	peer := Peer{Kind: PeerUser, ID: 7}
	msg := &tg.Message{ID: 8, PeerID: &tg.PeerUser{UserID: peer.ID}}
	var rich tg.RichMessage
	show := &tg.PageBlockSlideshow{}
	for _, id := range []int64{91, 92} {
		show.Items = append(show.Items, &tg.PageBlockPhoto{PhotoID: id})
		rich.Photos = append(rich.Photos, &tg.Photo{
			ID: id, FileReference: []byte{byte(id)}, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "s", Size: 3}},
		})
	}
	rich.Blocks = []tg.PageBlockClass{show}
	msg.SetRichMessage(rich)
	res := &tg.MessagesMessages{Messages: []tg.MessageClass{msg}, Users: []tg.UserClass{&tg.User{ID: peer.ID, Self: true}}}
	remember := func() {
		b.rememberAttachmentRefs(b.api, UpdateState{}, b.attachmentGeneration, time.Now(), res, peer)
	}
	lookup := func(id int, slide int64) *Attachment {
		return b.cachedAttachmentRef(b.api, peer, attachmentRefKey{msg: id, slide: slide})
	}
	remember()
	for _, id := range []int64{91, 92} {
		if got := lookup(8, id); got == nil || got.MediaID != id {
			t.Fatalf("missing or incorrect reference for photo %d", id)
		}
	}
	if lookup(9, 91) != nil || lookup(8, 0) != nil || lookup(8, 93) != nil {
		t.Fatal("slide matched another message, attachment or photo")
	}
	b.forgetAttachmentRef(b.api, attachmentRefKey{msg: 8, slide: 91}, lookup(8, 91))
	if lookup(8, 91) != nil || lookup(8, 92) == nil {
		t.Fatal("expired reference affected another photo")
	}
	msg.SetTTLPeriod(60)
	remember()
	if lookup(8, 92) != nil || slideshowFile(msg, 92) != nil {
		t.Fatal("timed message kept a usable reference")
	}
}
