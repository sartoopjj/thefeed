package tgbridge

import (
	"context"
	"strings"
	"unicode/utf16"

	"github.com/gotd/td/tg"
)

// PhotoSlide describes a photo inside a rich message, which has no message ID of its own.
type PhotoSlide struct {
	MediaID        int64          `json:"mediaId,string"`
	MediaWidth     int            `json:"mediaWidth,omitempty"`
	MediaHeight    int            `json:"mediaHeight,omitempty"`
	MediaSize      int64          `json:"mediaSize,omitempty"`
	PhotoQualities []PhotoQuality `json:"photoQualities"`
	Text           string         `json:"text,omitempty"`
	Entities       []Entity       `json:"entities,omitempty"`
}

type richPhotoSlide struct {
	photo   *tg.Photo
	caption tg.PageCaption
}

func richSlideshow(msg *tg.Message) ([]richPhotoSlide, tg.RichMessage) {
	rich, ok := msg.GetRichMessage()
	if !ok {
		return nil, rich
	}
	byID := make(map[int64]*tg.Photo, len(rich.Photos))
	for _, v := range rich.Photos {
		if p, ok := v.(*tg.Photo); ok && p.ID != 0 {
			byID[p.ID] = p
		}
	}
	var slides []richPhotoSlide
	for _, block := range rich.Blocks {
		show, ok := block.(*tg.PageBlockSlideshow)
		if !ok {
			continue
		}
		for _, item := range show.Items {
			if b, ok := item.(*tg.PageBlockPhoto); ok {
				if p := byID[b.PhotoID]; p != nil {
					slides = append(slides, richPhotoSlide{p, b.Caption})
				}
			}
		}
	}
	return slides, rich
}

type slideshowText struct {
	strings.Builder
	units    int
	entities []Entity
}

func (a *slideshowText) appendBlock(text tg.RichTextClass) {
	var block slideshowText
	block.writeRichText(text, 0)
	if strings.TrimSpace(block.String()) == "" {
		return
	}
	if a.units > 0 {
		a.WriteString("\n\n")
		a.units += 2
	}
	for _, e := range block.entities {
		e.Offset += a.units
		a.entities = append(a.entities, e)
	}
	a.WriteString(block.String())
	a.units += block.units
}

func (a *slideshowText) caption(c tg.PageCaption) {
	a.appendBlock(c.Text)
	a.appendBlock(c.Credit)
}

func (a *slideshowText) writeRichText(value tg.RichTextClass, depth int) {
	if depth >= 32 {
		return
	}
	start := a.units
	switch v := value.(type) {
	case *tg.TextPlain:
		a.WriteString(v.Text)
		for _, r := range v.Text {
			a.units += utf16.RuneLen(r)
		}
	case *tg.TextConcat:
		for _, part := range v.Texts {
			a.writeRichText(part, depth+1)
		}
	case interface{ GetText() tg.RichTextClass }:
		a.writeRichText(v.GetText(), depth+1)
	}
	if a.units == start {
		return
	}
	length := a.units - start
	var entity tg.MessageEntityClass
	switch v := value.(type) {
	case *tg.TextBold:
		entity = &tg.MessageEntityBold{Offset: start, Length: length}
	case *tg.TextItalic:
		entity = &tg.MessageEntityItalic{Offset: start, Length: length}
	case *tg.TextUnderline:
		entity = &tg.MessageEntityUnderline{Offset: start, Length: length}
	case *tg.TextStrike:
		entity = &tg.MessageEntityStrike{Offset: start, Length: length}
	case *tg.TextFixed:
		entity = &tg.MessageEntityCode{Offset: start, Length: length}
	case *tg.TextSpoiler:
		entity = &tg.MessageEntitySpoiler{Offset: start, Length: length}
	case *tg.TextURL:
		entity = &tg.MessageEntityTextURL{Offset: start, Length: length, URL: v.URL}
	}
	if entity != nil {
		a.entities = append(a.entities, entitiesOf([]tg.MessageEntityClass{entity})...)
	}
}

type attachmentSlideContextKey struct{}

// WithAttachmentSlide identifies a photo inside the requested message. The
// bridge resolves it against that message and applies the usual download policy.
func WithAttachmentSlide(ctx context.Context, id int64) context.Context {
	if id == 0 {
		return ctx
	}
	return context.WithValue(ctx, attachmentSlideContextKey{}, id)
}

func attachmentSlideID(ctx context.Context) int64 {
	id, _ := ctx.Value(attachmentSlideContextKey{}).(int64)
	return id
}
