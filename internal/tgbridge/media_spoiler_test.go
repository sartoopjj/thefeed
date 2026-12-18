package tgbridge

import (
	"encoding/json"
	"testing"

	"github.com/gotd/td/tg"
)

func TestMediaSpoilerAlbum(t *testing.T) {
	for i, media := range []tg.MessageMediaClass{
		&tg.MessageMediaPhoto{Spoiler: true}, &tg.MessageMediaPhoto{},
		&tg.MessageMediaDocument{Spoiler: true, Document: &tg.Document{Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{}}}},
		&tg.MessageMediaDocument{Spoiler: true, Document: &tg.Document{}},
	} {
		msg := &tg.Message{ID: i + 1}
		if doc, ok := media.(*tg.MessageMediaDocument); ok {
			doc.SetDocument(doc.Document)
		}
		msg.SetMedia(media)
		msg.SetGroupedID(123)
		out, _ := messageFrom(msg, nil)
		data, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var cached Message
		if err := json.Unmarshal(data, &cached); err != nil {
			t.Fatal(err)
		}
		if cached.AlbumID != "123" || (i == 3 && cached.MediaSpoiler != nil) || (i != 3 && (cached.MediaSpoiler == nil || *cached.MediaSpoiler != (i != 1))) {
			t.Fatalf("item %d: %s", i, data)
		}
	}
}
