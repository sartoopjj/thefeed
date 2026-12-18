package tgbridge

import (
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/thumbnail"
	"github.com/gotd/td/tg"
)

// PeerKind is what a dialog is; the UI lists each kind separately.
type PeerKind string

const (
	PeerUser    PeerKind = "user"
	PeerBot     PeerKind = "bot"
	PeerGroup   PeerKind = "group"
	PeerChannel PeerKind = "channel"
	PeerForum   PeerKind = "forum" // a group with topics
)

// Peer identifies one conversation. AccessHash is required to address a
// channel or user again later, so it travels with the id.
type Peer struct {
	Kind PeerKind `json:"kind"`
	// Strings on the wire: these exceed 2^53 and JavaScript corrupts them as
	// numbers, which Telegram then rejects as an invalid peer.
	ID         int64  `json:"id,string"`
	AccessHash int64  `json:"accessHash,string"`
	Title      string `json:"title"`
	Username   string `json:"username,omitempty"`
	Self       bool   `json:"self,omitempty"`
	// Usernames are the other active usernames, when it holds several
	// (collectible ones among them); Username is the main one.
	Usernames []string `json:"usernames,omitempty"`
	// ReadOnly means Telegram will not accept a message here: a broadcast
	// channel without post rights, or a group that bans sending. Absent means
	// writable, so a peer built without this stays as it was.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Thumb is the conversation's picture as a tiny JPEG, about 40px on its
	// longest side.
	//
	// It costs NOTHING to have. Telegram puts a stripped thumbnail inside the
	// user and chat objects that come with the conversation list, and
	// messages.getDialogs has no flag to leave it out -- so these bytes cross
	// the link whether or not anything reads them, and until now they were
	// read and thrown away. The real photo is a separate download from a media
	// data centre: five to fifteen kilobytes for the smallest size, which over
	// this transport is tens of round trips PER avatar. That is why only this
	// one is taken.
	Thumb []byte `json:"thumb,omitempty"`
	// DirectID is set on a channel that takes direct messages: the id of the
	// conversation (Telegram's "monoforum") that carries them.
	DirectID int64 `json:"directId,string,omitempty"`
	// Direct marks that conversation itself: messages to a channel's admins.
	Direct bool `json:"direct,omitempty"`
	// PaidStars is what each message to it costs in Telegram Stars, if the
	// channel charges; this client does not pay.
	PaidStars int64 `json:"paidStars,omitempty"`
	// Protected is Telegram's content protection: nothing here may be copied
	// or forwarded.
	Protected bool `json:"protected,omitempty"`
	// Members is the group's or channel's member count when Telegram sent
	// one with the entity; 0 means not known.
	Members int `json:"members,omitempty"`
}

// Dialog is one row in the chat list.
type Dialog struct {
	Peer   Peer `json:"peer"`
	Unread int  `json:"unread"`
	TopMsg int  `json:"topMsg,omitempty"`
	// When is the top message's unix time, for the list's stamp.
	When int `json:"when,omitempty"`
	// ReadOutbox is the highest message id of OURS the other side has read.
	// It is what turns a sent message's single tick into a double one.
	ReadOutbox int `json:"readOutbox,omitempty"`
	// ReadInbox is the highest message id WE have read, as Telegram knows it
	// -- the account's read mark, shared by every device on it. It is where
	// the "new messages" line goes, and the only honest source for it: a
	// local guess would draw the line in a different place on each device.
	ReadInbox int  `json:"readInbox,omitempty"`
	Pinned    bool `json:"pinned,omitempty"`
	// PinOrder is a pinned conversation's place among the pins, from 1, as
	// the list page gave them (Telegram lists pins first, in the user's
	// order). 0 when not pinned or not read from a list page.
	PinOrder     int    `json:"pinOrder,omitempty"`
	Preview      string `json:"preview,omitempty"`
	PreviewMedia string `json:"previewMedia,omitempty"`
	// Muted mirrors Telegram's own notification setting for this
	// conversation. A muted chat still counts unread -- it just must not
	// interrupt, which is the entire reason someone mutes a busy channel.
	Muted bool `json:"muted,omitempty"`
	// NotifyUnknown marks a row built from a difference rather than from the
	// conversation list. A difference carries messages, never notification
	// settings, so Muted above is not an answer for such a row -- it is the
	// zero value. Without this the cache could only ever guess "audible",
	// which is the wrong way to guess: it makes a silenced channel ring.
	NotifyUnknown bool `json:"notifyUnknown,omitempty"`
}

// Message is one message in a conversation, flattened for the UI.
type Message struct {
	ID      int    `json:"id"`
	Date    int    `json:"date"`
	Service bool   `json:"service,omitempty"`
	Text    string `json:"text"`
	Out     bool   `json:"out,omitempty"`
	FromID  int64  `json:"fromId,string,omitempty"`
	// From is the sender's name, resolved from the reply's own entities.
	From string `json:"from,omitempty"`
	// Media describes the attachment before an on-demand download. MediaName
	// is a file name or a sticker's emoji.
	Media          string         `json:"media,omitempty"`
	MediaName      string         `json:"mediaName,omitempty"`
	MediaSize      int64          `json:"mediaSize,omitempty"`
	PhotoQualities []PhotoQuality `json:"photoQualities,omitzero"`
	MediaWidth     int            `json:"mediaWidth,omitempty"`
	MediaHeight    int            `json:"mediaHeight,omitempty"`
	MediaSpoiler   *bool          `json:"mediaSpoiler,omitempty"` // nil for legacy history or unrelated media
	MediaID        int64          `json:"mediaId,string,omitempty"`
	AlbumID        string         `json:"albumId,omitempty"` // "0" means Telegram confirmed this is not a grouped album.
	Slides         []PhotoSlide   `json:"slides,omitempty"`
	// Buttons are a bot's inline keyboard, listed but not pressed.
	Buttons []Button `json:"buttons,omitempty"`
	// ReplyTo is the message this one answers, and ReplyQuote the part of it
	// the sender quoted. Both ride along with the message already, so showing
	// a reply costs nothing extra.
	ReplyTo       int    `json:"replyTo,omitempty"`
	ReplyQuote    string `json:"replyQuote,omitempty"`
	ReplyExternal bool   `json:"replyExternal,omitempty"`
	// Views and Reactions are what a channel post carries besides its text.
	// Shaped like the Mirror's (telemirror.Reaction) so the two sections show
	// the same thing the same way.
	Views     int        `json:"views,omitempty"`
	Reactions []Reaction `json:"reactions,omitempty"`
	// EditDate is when the text was last changed; an edit keeps the id, so
	// this is how a newer copy of a held message is told apart.
	EditDate int `json:"editDate,omitempty"`
	// Expires is when a self-destructing message (ttl_period) is gone. Telegram
	// deletes it then and requires clients to drop it locally as well.
	Expires int `json:"expires,omitempty"`
	// Forwarded marks a forwarded message; Fwd names its source when Telegram
	// says who that is.
	Forwarded bool   `json:"forwarded,omitempty"`
	Fwd       string `json:"fwd,omitempty"`
	// Protected forbids copying or forwarding this one message.
	Protected bool `json:"protected,omitempty"`
	// Timed marks self-destructing media, which is never forwarded or saved.
	Timed bool `json:"timed,omitempty"`
	// Entities is the message's formatting: bold, links, spoilers,
	// blockquotes and the rest. It arrives with the message at no extra cost,
	// and without it a post written with any of them reads as flat text --
	// which for a channel that formats heavily loses the structure the author
	// put there.
	Entities []Entity `json:"entities,omitempty"`
}

// Entity is one run of formatting over the message text.
//
// Offset and Length are in UTF-16 code units, as Telegram defines them. They
// are passed through unconverted on purpose: JavaScript strings are UTF-16,
// so the renderer indexes with them directly and there is no conversion to
// get wrong. (Go's own rune indexing is what needs the conversion, which is
// why the server-side link embedder carries a mapping table.)
type Entity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	// URL carries the target of a text_url, and the language of a pre block.
	URL string `json:"url,omitempty"`
	// Collapsed marks an expandable blockquote.
	Collapsed bool `json:"collapsed,omitempty"`
}

// entitiesOf maps Telegram's entity list to the subset the UI can render.
//
// Unknown types are dropped rather than guessed at: an entity we do not
// understand must not change how the text reads.
func entitiesOf(in []tg.MessageEntityClass) []Entity {
	if len(in) == 0 {
		return nil
	}
	out := make([]Entity, 0, len(in))
	for _, e := range in {
		var ent Entity
		switch v := e.(type) {
		case *tg.MessageEntityBold:
			ent = Entity{Type: "bold", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityItalic:
			ent = Entity{Type: "italic", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityUnderline:
			ent = Entity{Type: "underline", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityStrike:
			ent = Entity{Type: "strike", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntitySpoiler:
			ent = Entity{Type: "spoiler", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityCode:
			ent = Entity{Type: "code", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityPre:
			ent = Entity{Type: "pre", Offset: v.Offset, Length: v.Length, URL: v.Language}
		case *tg.MessageEntityBlockquote:
			// Collapsed is the expandable kind, which is the newest of these
			// and the reason channels started formatting long posts again.
			ent = Entity{Type: "blockquote", Offset: v.Offset, Length: v.Length, Collapsed: v.Collapsed}
		case *tg.MessageEntityTextURL:
			u := strings.TrimSpace(v.URL)
			// Only schemes a link may safely carry. javascript: and data:
			// reach the renderer otherwise, and the renderer writes an href.
			if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") &&
				!strings.HasPrefix(u, "tg://") {
				continue
			}
			ent = Entity{Type: "text_url", Offset: v.Offset, Length: v.Length, URL: u}
		case *tg.MessageEntityURL:
			ent = Entity{Type: "url", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityMention:
			ent = Entity{Type: "mention", Offset: v.Offset, Length: v.Length}
		case *tg.MessageEntityHashtag:
			ent = Entity{Type: "hashtag", Offset: v.Offset, Length: v.Length}
		default:
			continue
		}
		if ent.Length <= 0 || ent.Offset < 0 {
			continue
		}
		out = append(out, ent)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Reaction is one emoji and how many people picked it. Chosen marks the one
// this account picked, so the UI can highlight it and a second tap can mean
// "take it back" rather than "react again".
type Reaction struct {
	Emoji  string `json:"emoji"`
	Count  int    `json:"count"`
	Chosen bool   `json:"chosen,omitempty"`
}

// Button is one key of an inline keyboard; URL is set only for the kind that
// leads somewhere.
type Button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	Row  int    `json:"row"`
}

// buttonsOf flattens an inline keyboard. Only the inline kind is carried: a
// reply keyboard is a suggestion for the text box, not part of the message.
func buttonsOf(markup tg.ReplyMarkupClass) []Button {
	inline, ok := markup.(*tg.ReplyInlineMarkup)
	if !ok {
		return nil
	}
	var out []Button
	for i, row := range inline.Rows {
		for _, b := range row.Buttons {
			// Telegram moved the button's KIND into its own field: the label
			// lives on the button, what it does lives in Type. Previously
			// each kind was a separate button type.
			out = append(out, Button{Text: b.Text, URL: buttonURL(b.Type), Row: i})
		}
	}
	return out
}

// buttonURL returns the link a button opens, or "" when it does something
// else (a callback, a game, a web view). Only the kinds that are a plain
// navigation are carried -- the same two the UI has always linked.
func buttonURL(t tg.InlineButtonTypeClass) string {
	switch v := t.(type) {
	case *tg.InlineButtonTypeURL:
		return v.URL
	case *tg.InlineButtonTypeURLAuth:
		return v.URL
	}
	return ""
}

// Media kinds. Short keys: the UI translates them.
const (
	MediaPhoto = "photo"
	// A self-destructing photo or video whose time is up: Telegram keeps the
	// message and drops the file.
	MediaPhotoExpired = "photo_expired"
	MediaVideoExpired = "video_expired"
	MediaVideo        = "video"
	MediaVideoNote    = "videonote"
	MediaVoice        = "voice"
	MediaAudio        = "audio"
	MediaSticker      = "sticker"
	MediaGIF          = "gif"
	MediaFile         = "file"
	MediaGeo          = "geo"
	MediaContact      = "contact"
	MediaPoll         = "poll"
	MediaGame         = "game"
	MediaInvoice      = "invoice"
	MediaDice         = "dice"
	MediaStory        = "story"
	MediaOther        = "other"
)

// mediaOf names an attachment. A link preview is not one: the link is already
// in the text.
func mediaOf(m tg.MessageMediaClass) (kind, name string, size int64) {
	switch v := m.(type) {
	case *tg.MessageMediaPhoto:
		if p, ok := v.Photo.(*tg.Photo); ok {
			_, size := photoVariant(p)
			return MediaPhoto, "", size
		}
		return MediaPhoto, "", 0
	case *tg.MessageMediaDocument:
		d, has := v.GetDocument()
		if !has {
			return MediaFile, "", 0
		}
		doc, ok := d.AsNotEmpty()
		if !ok {
			return MediaFile, "", 0
		}
		kind, name, size = documentKind(doc)
		if v.Round && kind != MediaSticker {
			kind = MediaVideoNote
		}
		return kind, name, size
	case *tg.MessageMediaGeo, *tg.MessageMediaGeoLive, *tg.MessageMediaVenue:
		return MediaGeo, "", 0
	case *tg.MessageMediaContact:
		return MediaContact, v.FirstName, 0
	case *tg.MessageMediaPoll:
		return MediaPoll, v.Poll.Question.Text, 0
	case *tg.MessageMediaGame:
		return MediaGame, v.Game.Title, 0
	case *tg.MessageMediaInvoice:
		return MediaInvoice, v.Title, 0
	case *tg.MessageMediaDice:
		return MediaDice, v.Emoticon, 0
	case *tg.MessageMediaStory:
		return MediaStory, "", 0
	case *tg.MessageMediaWebPage:
		return "", "", 0
	case *tg.MessageMediaEmpty:
		return "", "", 0
	}
	return MediaOther, "", 0
}

// selfDestruct reports a photo or video with a view timer, and whether its
// time is already up: the timer stays on the message, the file does not.
func selfDestruct(m tg.MessageMediaClass) (timed, expired bool) {
	switch v := m.(type) {
	case *tg.MessageMediaPhoto:
		_, timed = v.GetTTLSeconds()
		p, ok := v.GetPhoto()
		_, real := p.(*tg.Photo)
		return timed, timed && (!ok || !real)
	case *tg.MessageMediaDocument:
		_, timed = v.GetTTLSeconds()
		d, ok := v.GetDocument()
		_, real := d.(*tg.Document)
		return timed, timed && (!ok || !real)
	}
	return false, false
}

func expiredKind(m tg.MessageMediaClass) string {
	if _, ok := m.(*tg.MessageMediaDocument); ok {
		return MediaVideoExpired
	}
	return MediaPhotoExpired
}

// documentKind tells apart what Telegram models as one "document" — sticker,
// video, voice, file — by its attributes.
func documentKind(doc *tg.Document) (kind, name string, size int64) {
	size = doc.Size
	kind = MediaFile
	animated := false
	for _, a := range doc.Attributes {
		switch at := a.(type) {
		case *tg.DocumentAttributeSticker:
			return MediaSticker, at.Alt, size
		case *tg.DocumentAttributeCustomEmoji:
			return MediaSticker, at.Alt, size
		case *tg.DocumentAttributeAnimated:
			animated = true
		case *tg.DocumentAttributeVideo:
			if at.RoundMessage {
				kind = MediaVideoNote
			} else if kind != MediaSticker {
				kind = MediaVideo
			}
		case *tg.DocumentAttributeAudio:
			if at.Voice {
				kind = MediaVoice
			} else {
				kind = MediaAudio
				if at.Title != "" {
					name = at.Title
				}
			}
		case *tg.DocumentAttributeFilename:
			if name == "" {
				name = at.FileName
			}
		}
	}
	// An animated document with no sound is a GIF, whatever else it claims.
	if (animated || doc.MimeType == "image/gif") && (kind == MediaVideo || kind == MediaFile) {
		kind = MediaGIF
	}
	return kind, name, size
}

// peerFromUser maps a tg.User. A bot is listed apart from a person: the UI
// shows them in different places.
func peerFromUser(u *tg.User) Peer {
	kind := PeerUser
	if u.Bot {
		kind = PeerBot
	}
	title := u.FirstName
	if u.LastName != "" {
		if title != "" {
			title += " "
		}
		title += u.LastName
	}
	main, more := usernames(u.Username, u.Usernames)
	if title == "" {
		title = main
	}
	return Peer{
		Kind: kind, ID: u.ID, AccessHash: u.AccessHash,
		Title: title, Username: main, Usernames: more, Thumb: userThumb(u), Self: u.Self,
	}
}

// usernames picks the main username and the other active ones. With several,
// Telegram leaves the plain one empty and lists them all; the first active is
// the main one. Inactive ones are not in use and are left out.
func usernames(plain string, list []tg.Username) (string, []string) {
	main := plain
	var more []string
	for _, u := range list {
		if !u.Active || u.Username == "" || u.Username == main {
			continue
		}
		if main == "" {
			main = u.Username
			continue
		}
		more = append(more, u.Username)
	}
	return main, more
}

// peerFromChat maps a legacy (basic) group.
func peerFromChat(c *tg.Chat) Peer {
	readOnly := c.Left || c.Deactivated
	if b, ok := c.GetDefaultBannedRights(); ok && b.SendMessages && !c.Creator {
		readOnly = true
	}
	return Peer{Kind: PeerGroup, ID: c.ID, Title: c.Title, ReadOnly: readOnly, Thumb: chatThumb(c.Photo),
		Protected: c.Noforwards, Members: c.ParticipantsCount}
}

// peerFromChannel maps a channel, supergroup or forum, which Telegram models
// as one type with flags.
func peerFromChannel(c *tg.Channel) Peer {
	kind := PeerChannel
	if c.Megagroup {
		kind = PeerGroup
		if c.Forum {
			kind = PeerForum
		}
	}
	main, more := usernames(c.Username, c.Usernames)
	p := Peer{
		Kind: kind, ID: c.ID, AccessHash: c.AccessHash,
		Title: c.Title, Username: main, Usernames: more, ReadOnly: channelReadOnly(c),
		Thumb: chatThumb(c.Photo), Protected: c.Noforwards,
	}
	p.Members, _ = c.GetParticipantsCount()
	if c.BroadcastMessagesAllowed {
		p.DirectID, _ = c.GetLinkedMonoforumID()
	}
	if c.Monoforum {
		// Written to without joining, so "left" says nothing about whether a
		// message is accepted here. A group, whatever its forum flag: it is one
		// conversation with the channel.
		p.Kind, p.Direct, p.ReadOnly = PeerGroup, true, false
		p.PaidStars, _ = c.GetSendPaidMessagesStars()
	}
	return p
}

// channelReadOnly reports whether Telegram would refuse a message. A broadcast
// channel takes one only from someone who may post; a group refuses one from a
// member it has banned, or from anyone when sending is banned by default.
func channelReadOnly(c *tg.Channel) bool {
	if c.Left {
		return true
	}
	admin, isAdmin := c.GetAdminRights()
	if c.Broadcast {
		return !c.Creator && !(isAdmin && admin.PostMessages)
	}
	if b, ok := c.GetBannedRights(); ok && b.SendMessages {
		return true
	}
	if b, ok := c.GetDefaultBannedRights(); ok && b.SendMessages {
		// An admin is not subject to the default restrictions.
		return !c.Creator && !isAdmin
	}
	return false
}

// inputPeer converts a Peer back into something the API can address.
func (p Peer) inputPeer() tg.InputPeerClass {
	switch p.Kind {
	case PeerChannel, PeerForum:
		return &tg.InputPeerChannel{ChannelID: p.ID, AccessHash: p.AccessHash}
	case PeerGroup:
		// A supergroup carries an access hash; a legacy group does not.
		if p.AccessHash != 0 {
			return &tg.InputPeerChannel{ChannelID: p.ID, AccessHash: p.AccessHash}
		}
		return &tg.InputPeerChat{ChatID: p.ID}
	default:
		return &tg.InputPeerUser{UserID: p.ID, AccessHash: p.AccessHash}
	}
}

// messageFrom flattens a tg.MessageClass. A service message is kept and marked
// so the caller's "newer than" cursor can move past it.
func messageFrom(m tg.MessageClass, names map[string]string) (Message, bool) {
	if svc, ok := m.(*tg.MessageService); ok {
		return Message{ID: svc.ID, Date: svc.Date, Out: svc.Out, Service: true}, true
	}
	msg, ok := m.(*tg.Message)
	if !ok {
		return Message{}, false
	}
	out := Message{ID: msg.ID, Date: msg.Date, Text: msg.Message, Out: msg.Out, Protected: msg.Noforwards}
	if fwd, ok := msg.GetFwdFrom(); ok {
		out.Forwarded, out.Fwd = true, fwdName(fwd, names)
	}
	if media, has := msg.GetMedia(); has {
		out.Media, out.MediaName, out.MediaSize = mediaOf(media)
		out.MediaID = attachmentMediaID(media)
		if photo, ok := media.(*tg.MessageMediaPhoto); ok {
			spoiler := photo.Spoiler
			out.MediaSpoiler = &spoiler
			// A missing field in the local history belongs to an older cache.
			out.PhotoQualities = []PhotoQuality{}
			if p, ok := photo.Photo.(*tg.Photo); ok {
				out.MediaWidth, out.MediaHeight = photoDimensions(p)
				if messageFile(msg) != nil {
					if qualities := photoQualities(p); len(qualities) > 0 {
						out.PhotoQualities = qualities
					}
				}
			}
		}
		// Reuse dimensions already present in history, including before download.
		if d, ok := media.(*tg.MessageMediaDocument); ok && (out.Media == MediaVideo || out.Media == MediaGIF) {
			spoiler := d.Spoiler
			out.MediaSpoiler = &spoiler
			if doc, ok := d.Document.(*tg.Document); ok {
				for _, attr := range doc.Attributes {
					if v, ok := attr.(*tg.DocumentAttributeVideo); ok && v.W > 0 && v.H > 0 {
						out.MediaWidth, out.MediaHeight = v.W, v.H
						break
					}
					if img, ok := attr.(*tg.DocumentAttributeImageSize); ok && out.Media == MediaGIF && img.W > 0 && img.H > 0 {
						out.MediaWidth, out.MediaHeight = img.W, img.H
					}
				}
			}
		}
		if timed, expired := selfDestruct(media); timed {
			out.Timed, out.Protected = true, true
			if expired {
				out.Media, out.MediaName, out.MediaSize = expiredKind(media), "", 0
			}
		}
	}
	if id, ok := msg.GetGroupedID(); ok {
		out.AlbumID = strconv.FormatInt(id, 10)
	} else if out.Media != "" || out.Text == "" {
		out.AlbumID = "0"
	}
	out.Entities = entitiesOf(msg.Entities)
	if slides, rich := richSlideshow(msg); len(slides) > 0 {
		if out.AlbumID == "" {
			out.AlbumID = "0"
		}
		if out.Text == "" {
			var text slideshowText
			for _, block := range rich.Blocks {
				switch b := block.(type) {
				case *tg.PageBlockSlideshow:
					text.caption(b.Caption)
				case interface{ GetText() tg.RichTextClass }:
					text.appendBlock(b.GetText())
				}
			}
			out.Text, out.Entities = text.String(), text.entities
		}
		for _, s := range slides {
			p := s.photo
			w, h := photoDimensions(p)
			_, size := photoVariant(p)
			var caption slideshowText
			caption.caption(s.caption)
			out.Slides = append(out.Slides, PhotoSlide{
				MediaID: p.ID, MediaWidth: w, MediaHeight: h, MediaSize: size,
				PhotoQualities: photoQualities(p), Text: caption.String(), Entities: caption.entities,
			})
		}
	}
	if markup, has := msg.GetReplyMarkup(); has {
		out.Buttons = buttonsOf(markup)
	}
	if v, ok := msg.GetViews(); ok {
		out.Views = v
	}
	if d, ok := msg.GetEditDate(); ok {
		out.EditDate = d
	}
	if ttl, ok := msg.GetTTLPeriod(); ok && ttl > 0 {
		out.Expires = msg.Date + ttl
	}
	out.Reactions = reactionsOf(msg)
	if h, ok := msg.GetReplyTo(); ok {
		if hdr, ok := h.(*tg.MessageReplyHeader); ok {
			out.ReplyTo, _ = hdr.GetReplyToMsgID()
			out.ReplyQuote, _ = hdr.GetQuoteText()
			if target, has := hdr.GetReplyToPeerID(); has {
				out.ReplyExternal = peerKey(target) != peerKey(msg.PeerID)
			}
		}
	}
	if from, ok := msg.GetFromID(); ok {
		switch f := from.(type) {
		case *tg.PeerUser:
			out.FromID = f.UserID
		case *tg.PeerChannel:
			out.FromID = f.ChannelID
		case *tg.PeerChat:
			out.FromID = f.ChatID
		}
		// Keyed by type AND id: a user and a channel can share a number.
		out.From = names[peerKey(from)]
	}
	return out, true
}

// senderNames indexes the entities a reply carries, by the same key peerKey
// produces, so a message's sender can be named without another request.
// reactionsOf flattens Telegram's reaction counts. Custom (premium) emoji have
// no unicode form, so they are counted under a single placeholder rather than
// dropped -- a post with only custom reactions should not look like it has
// none.
func reactionsOf(msg *tg.Message) []Reaction {
	rs, ok := msg.GetReactions()
	if !ok {
		return nil
	}
	return reactionCounts(rs)
}

// reactionCounts is the same flattening for counts that arrive on their own,
// in an update rather than attached to a message.
func reactionCounts(rs tg.MessageReactions) []Reaction {
	out := make([]Reaction, 0, len(rs.Results))
	for _, r := range rs.Results {
		emoji := "\u2b50"
		if e, ok := r.Reaction.(*tg.ReactionEmoji); ok {
			emoji = e.Emoticon
		}
		_, chosen := r.GetChosenOrder()
		out = append(out, Reaction{Emoji: emoji, Count: r.Count, Chosen: chosen})
	}
	return out
}

// fwdName is the "Forwarded from" name: the source if Telegram sent it along,
// else the name a sender who hides their account chose to show.
func fwdName(h tg.MessageFwdHeader, names map[string]string) string {
	if from, ok := h.GetFromID(); ok {
		if n := names[peerKey(from)]; n != "" {
			return n
		}
	}
	if n, ok := h.GetFromName(); ok && n != "" {
		return n
	}
	n, _ := h.GetPostAuthor()
	return n
}

func senderNames(users []tg.UserClass, chats []tg.ChatClass) map[string]string {
	names := make(map[string]string, len(users)+len(chats))
	for _, u := range users {
		if uu, ok := u.(*tg.User); ok {
			names["u"+itoa64(uu.ID)] = peerFromUser(uu).Title
		}
	}
	for _, c := range chats {
		switch cc := c.(type) {
		case *tg.Chat:
			names["c"+itoa64(cc.ID)] = cc.Title
		case *tg.Channel:
			names["h"+itoa64(cc.ID)] = cc.Title
		}
	}
	return names
}

// userThumb / chatThumb lift the stripped thumbnail Telegram already sent and
// expand it into a real JPEG.
//
// The stripped form is the image with a fixed JPEG header removed -- a hundred
// or two hundred bytes on the wire. The header itself is a constant that lives
// in gotd and never travels, so expanding costs nothing but the bytes already
// received. Anything unreadable is simply dropped: a conversation with no
// picture falls back to its initial, which is what it did before.
func userThumb(u *tg.User) []byte {
	p, ok := u.GetPhoto()
	if !ok {
		return nil
	}
	up, ok := p.(*tg.UserProfilePhoto)
	if !ok {
		return nil
	}
	raw, ok := up.GetStrippedThumb()
	if !ok {
		return nil
	}
	return expandThumb(raw)
}

func chatThumb(p tg.ChatPhotoClass) []byte {
	cp, ok := p.(*tg.ChatPhoto)
	if !ok {
		return nil
	}
	raw, ok := cp.GetStrippedThumb()
	if !ok {
		return nil
	}
	return expandThumb(raw)
}

func expandThumb(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	jpg, err := thumbnail.Expand(raw)
	if err != nil {
		return nil
	}
	return jpg
}
