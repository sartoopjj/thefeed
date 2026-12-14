package tgbridge

import (
	"testing"

	"github.com/gotd/td/tg"
)

func TestStickerAttachmentMetadata(t *testing.T) {
	for mime, ext := range map[string]string{"image/webp": "webp", "image/png": "png", "application/x-tgsticker": "tgs", "video/webm": "webm"} {
		doc := &tg.Document{ID: 42, MimeType: mime, Size: 975, Attributes: []tg.DocumentAttributeClass{
			&tg.DocumentAttributeVideo{}, &tg.DocumentAttributeAnimated{}, &tg.DocumentAttributeSticker{Alt: "🥰"},
		}}
		m := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 2}}
		d := &tg.MessageMediaDocument{}
		d.SetDocument(doc)
		m.SetMedia(d)
		if k, emoji, n := mediaOf(d); k != MediaSticker || emoji != "🥰" || n != 975 {
			t.Fatalf("unexpected sticker metadata %s %s %d", k, emoji, n)
		}
		a, err := messageAttachment(&tg.MessagesMessages{Messages: []tg.MessageClass{m}}, Peer{ID: 2, Kind: PeerUser}, 1)
		if err != nil || a.MIME != mime || a.Name != "sticker-42."+ext {
			t.Fatalf("unexpected %s attachment %+v, %v", mime, a, err)
		}
	}
}
