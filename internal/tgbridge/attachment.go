package tgbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/sync/errgroup"
)

var ErrAttachmentUnavailable = errors.New("Telegram attachment is restricted or unavailable")

var errAttachmentChatMissing = fmt.Errorf("%w: missing chat settings", ErrAttachmentUnavailable)

// Attachment describes the original document or a downloadable JPEG variant.
type Attachment struct {
	Name, MIME string
	Size       int64
	MediaID    int64
	EditDate   int
	dc         int
	photo      *tg.Photo
	location   tg.InputFileLocationClass
}

// PhotoQuality describes a complete JPEG offered by Telegram.
type PhotoQuality struct {
	ID     string `json:"id"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Size   int64  `json:"size"`
}

const PhotoQualityIDs = "abcdefghijklmnopqrstuvwxyz"

func ValidPhotoQuality(id string) bool {
	return id == "" || (len(id) == 1 && strings.Contains(PhotoQualityIDs, id))
}

func photoQualities(photo *tg.Photo) []PhotoQuality {
	var qualities []PhotoQuality
	for _, variant := range photo.Sizes {
		q := PhotoQuality{ID: variant.GetType()}
		if q.ID == "" || !ValidPhotoQuality(q.ID) {
			continue
		}
		switch v := variant.(type) {
		case *tg.PhotoSize:
			q.Width, q.Height, q.Size = v.W, v.H, int64(v.Size)
		case *tg.PhotoSizeProgressive:
			q.Width, q.Height = v.W, v.H
			// Progressive scan sizes are offsets within one JPEG.
			for _, scan := range v.Sizes {
				q.Size = max(q.Size, int64(scan))
			}
		}
		if q.Size > 0 {
			qualities = append(qualities, q)
		}
	}
	sort.SliceStable(qualities, func(i, j int) bool { return qualities[i].Size < qualities[j].Size })
	return qualities
}

func photoVariant(photo *tg.Photo) (kind string, size int64) {
	if sizes := photoQualities(photo); len(sizes) > 0 {
		return sizes[0].ID, sizes[0].Size
	}
	return "", 0
}

type photoQualityKey struct{}

func WithPhotoQuality(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, photoQualityKey{}, id)
}

func (a *Attachment) selectPhotoQuality(id string) (*Attachment, error) {
	if id == "" {
		return a, nil
	}
	if a.photo != nil {
		for _, q := range photoQualities(a.photo) {
			if q.ID == id {
				chosen := *a
				chosen.Size = q.Size
				chosen.location = a.photo.AsInputPhotoFileLocation(q.ID)
				return &chosen, nil
			}
		}
	}
	return nil, ErrAttachmentUnavailable
}

func photoDimensions(photo *tg.Photo) (width, height int) {
	for _, raw := range photo.Sizes {
		var w, h int
		switch size := raw.(type) {
		case *tg.PhotoSize:
			w, h = size.W, size.H
		case *tg.PhotoSizeProgressive:
			w, h = size.W, size.H
		}
		if w > width && h > 0 {
			width, height = w, h
		}
	}
	return width, height
}

func attachmentName(name, fallback string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name))
	if strings.Trim(name, ". ") == "" {
		return fallback
	}
	return name
}

func messageAttachment(res tg.MessagesMessagesClass, peer Peer, id int, slide ...int64) (*Attachment, error) {
	list, ok := res.AsModified()
	if !ok || peer.Protected {
		return nil, ErrAttachmentUnavailable
	}
	if peer.Kind != PeerUser && peer.Kind != PeerBot {
		if err := attachmentChatPolicy(list.GetChats(), peer); err != nil {
			return nil, err
		}
	}
	for _, raw := range list.GetMessages() {
		msg, ok := raw.(*tg.Message)
		if !ok || msg.ID != id || peerKey(msg.PeerID) != mappedPeerKey(peer) {
			continue
		}
		var file *Attachment
		if len(slide) > 0 && slide[0] != 0 {
			file = slideshowFile(msg, slide[0])
		} else {
			file = messageFile(msg)
		}
		if file != nil {
			return file, nil
		}
		break
	}
	return nil, ErrAttachmentUnavailable
}

func attachmentChatPolicy(chats []tg.ChatClass, peer Peer) error {
	for _, raw := range chats {
		switch chat := raw.(type) {
		case *tg.Chat:
			if !peer.ChannelBased() && chat.ID == peer.ID {
				if chat.Noforwards {
					return ErrAttachmentUnavailable
				}
				return nil
			}
		case *tg.Channel:
			if peer.ChannelBased() && chat.ID == peer.ID {
				if chat.Noforwards {
					return ErrAttachmentUnavailable
				}
				if !chat.Min {
					return nil
				}
			}
		case *tg.ChatForbidden:
			if !peer.ChannelBased() && chat.ID == peer.ID {
				return ErrAttachmentUnavailable
			}
		case *tg.ChannelForbidden:
			if peer.ChannelBased() && chat.ID == peer.ID {
				return ErrAttachmentUnavailable
			}
		}
	}
	return errAttachmentChatMissing
}

// messageFile is the common eligibility check for fresh and cached references.
func messageFile(msg *tg.Message) *Attachment {
	if !attachmentMessageAllowed(msg) {
		return nil
	}
	switch m := msg.Media.(type) {
	case *tg.MessageMediaPhoto:
		if p, ok := m.Photo.(*tg.Photo); ok {
			return photoFile(p, msg.EditDate)
		}
	case *tg.MessageMediaDocument:
		if d, ok := m.Document.(*tg.Document); ok && d.Size >= 0 {
			name := ""
			for _, attr := range d.Attributes {
				if f, ok := attr.(*tg.DocumentAttributeFilename); ok {
					name = f.FileName
					break
				}
			}
			typ, _, err := mime.ParseMediaType(d.MimeType)
			if err != nil || !strings.Contains(typ, "/") {
				typ = "application/octet-stream"
			}
			fallback := fmt.Sprintf("file-%d", d.ID)
			if kind, _, _ := documentKind(d); kind == MediaSticker {
				ext := map[string]string{"image/webp": ".webp", "image/png": ".png", "video/webm": ".webm", "application/x-tgsticker": ".tgs"}[typ]
				fallback = fmt.Sprintf("sticker-%d%s", d.ID, ext)
			}
			return &Attachment{
				Name: attachmentName(name, fallback), MIME: typ,
				Size: d.Size, MediaID: d.ID, EditDate: msg.EditDate, dc: d.DCID, location: d.AsInputDocumentFileLocation(""),
			}
		}
	}
	return nil
}

func attachmentMessageAllowed(msg *tg.Message) bool {
	timed, _ := selfDestruct(msg.Media)
	ttl, _ := msg.GetTTLPeriod()
	return !msg.Noforwards && !timed && ttl <= 0
}

func photoFile(p *tg.Photo, editDate int) *Attachment {
	kind, size := photoVariant(p)
	if size <= 0 {
		return nil
	}
	return &Attachment{
		Name: fmt.Sprintf("photo-%d.jpg", p.ID), MIME: "image/jpeg",
		Size: size, MediaID: p.ID, EditDate: editDate, dc: p.DCID, photo: p, location: p.AsInputPhotoFileLocation(kind),
	}
}

func slideshowFile(msg *tg.Message, id int64) *Attachment {
	if !attachmentMessageAllowed(msg) {
		return nil
	}
	slides, _ := richSlideshow(msg)
	for _, s := range slides {
		if s.photo.ID == id {
			return photoFile(s.photo, msg.EditDate)
		}
	}
	return nil
}

// DownloadAttachment resolves a fresh reference on the selected session. The
// caller receives the authoritative metadata before the first file RPC.
func (b *Bridge) DownloadAttachment(ctx context.Context, peer Peer, id int, begin func(*Attachment) (io.Writer, error)) error {
	return b.downloadAttachment(ctx, peer, id, false, func(a *Attachment) (io.Writer, int64, error) {
		out, err := begin(a)
		return out, 0, err
	})
}

// DownloadAttachmentFrom uses an eligible cached reference or resolves the
// message again before opening the writer for the remaining bytes.
func (b *Bridge) DownloadAttachmentFrom(ctx context.Context, peer Peer, id int, begin func(*Attachment) (io.Writer, int64, error)) error {
	return b.downloadAttachment(ctx, peer, id, true, begin)
}

func (b *Bridge) downloadAttachment(ctx context.Context, peer Peer, id int, resume bool, begin func(*Attachment) (io.Writer, int64, error)) error {
	client, api, err := b.snapshot()
	if err != nil {
		return err
	}
	if peer.Protected {
		return ErrAttachmentUnavailable
	}
	var a *Attachment
	key := attachmentRefKey{msg: id, slide: attachmentSlideID(ctx)}
	if resume {
		a = b.cachedAttachmentRef(api, peer, key)
	}
	cached := a != nil
	if !cached {
		a, err = b.resolveAttachmentForDownload(ctx, api, peer, id)
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	quality, _ := ctx.Value(photoQualityKey{}).(string)
	chosen, err := a.selectPhotoQuality(quality)
	if err != nil {
		return err
	}
	out, offset, err := begin(chosen)
	if err != nil {
		return err
	}
	if offset == chosen.Size {
		return nil
	}
	fileAPI := api
	if a.dc != client.Config().ThisDC {
		pool, err := client.MediaOnly(ctx, a.dc, 1)
		if err != nil {
			return err
		}
		defer pool.Close()
		fileAPI = tg.NewClient(pool)
	}
	err = chosen.streamFrom(ctx, fileAPI.UploadGetFile, out, offset)
	if cached && tgerr.Is(err, "FILE_REFERENCE_EXPIRED", "FILE_REFERENCE_INVALID") {
		// The next background attempt revalidates the message before
		// resuming the authenticated local checkpoint.
		b.forgetAttachmentRef(api, key, a)
	}
	return err
}

func (b *Bridge) resolveAttachmentForDownload(ctx context.Context, api *tg.Client, peer Peer, id int) (*Attachment, error) {
	b.mu.Lock()
	savedMessages := peer.Kind == PeerUser && peer.ID > 0 && b.api == api && b.selfID == peer.ID
	b.mu.Unlock()
	// Saved Messages has no chat-wide protection setting. The fresh
	// message still has to pass the same per-message download checks.
	if savedMessages || (peer.Kind != PeerUser && peer.Kind != PeerBot) {
		started := time.Now()
		file, err := resolveAttachment(ctx, api, peer, id)
		if err == nil || errors.Is(err, ErrAttachmentUnavailable) {
			b.applyAttachmentPolicy(api, peer, started, err == nil)
		}
		return file, err
	}
	var a *Attachment
	// Both checks must finish before the writer is opened. Starting them
	// together saves the wait between RPCs on a slow tunnel.
	checks, checkCtx := errgroup.WithContext(ctx)
	checks.Go(func() error {
		var err error
		a, err = resolveAttachment(checkCtx, api, peer, id)
		return err
	})
	checks.Go(func() error {
		started := time.Now()
		err := privateAttachmentPolicy(checkCtx, api, peer)
		if err == nil || errors.Is(err, ErrAttachmentUnavailable) {
			b.applyAttachmentPolicy(api, peer, started, err == nil)
		}
		return err
	})
	if err := checks.Wait(); err != nil {
		return nil, err
	}
	return a, nil
}

func privateAttachmentPolicy(ctx context.Context, api *tg.Client, peer Peer) error {
	full, err := api.UsersGetFullUser(ctx, &tg.InputUser{UserID: peer.ID, AccessHash: peer.AccessHash})
	if err != nil {
		return err
	}
	if !privateAttachmentAllowed(full.FullUser, peer) {
		return ErrAttachmentUnavailable
	}
	return nil
}

func privateAttachmentAllowed(user tg.UserFull, peer Peer) bool {
	return user.ID == peer.ID && !user.NoforwardsMyEnabled && !user.NoforwardsPeerEnabled
}

func resolveAttachment(ctx context.Context, api *tg.Client, peer Peer, id int) (*Attachment, error) {
	var err error
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: id}}
	var res tg.MessagesMessagesClass
	if peer.ChannelBased() {
		res, err = api.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: &tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.AccessHash}, ID: ids})
	} else {
		res, err = api.MessagesGetMessages(ctx, ids)
	}
	if err != nil {
		return nil, err
	}
	a, err := messageAttachment(res, peer, id, attachmentSlideID(ctx))
	// getMessages can return a minimal channel, or omit the chat entity.
	// Resolve its current settings before treating that message as exportable.
	if errors.Is(err, errAttachmentChatMissing) {
		var chats tg.MessagesChatsClass
		if peer.ChannelBased() {
			chats, err = api.ChannelsGetChannels(ctx, []tg.InputChannelClass{&tg.InputChannel{ChannelID: peer.ID, AccessHash: peer.AccessHash}})
		} else {
			chats, err = api.MessagesGetChats(ctx, []int64{peer.ID})
		}
		if err != nil {
			return nil, err
		}
		list, _ := res.AsModified()
		a, err = messageAttachment(&tg.MessagesMessages{Messages: list.GetMessages(), Chats: chats.GetChats()}, peer, id, attachmentSlideID(ctx))
	}
	return a, err
}

func (a *Attachment) streamFrom(ctx context.Context, get func(context.Context, *tg.UploadGetFileRequest) (tg.UploadFileClass, error), out io.Writer, offset int64) error {
	if offset < 0 || offset > a.Size || (offset != a.Size && offset%1024 != 0) {
		return errors.New("invalid attachment resume offset")
	}
	// Each getFile costs a separate encrypted request over DNS. Fetch small
	// files in one authenticated reply, bounding lost work on disconnect.
	// Keep the existing checkpoints for larger files and partial downloads.
	single := offset == 0 && a.Size <= 16*1024
	part := 1024
	if single {
		for int64(part) < a.Size {
			part *= 2
		}
	} else {
		for part < 64*1024 && int64(part*8) <= a.Size {
			part *= 2
		}
	}
	// Keep at most one range ahead of the writer. Each reply is independently
	// authenticated by gotd. Only a contiguous verified prefix reaches disk.
	type result struct {
		data []byte
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	request := func(off int64, limit int) <-chan result {
		done := make(chan result, 1)
		workers.Go(func() {
			res, err := get(ctx, &tg.UploadGetFileRequest{Location: a.location, Offset: off, Limit: limit, Precise: limit < 4096})
			if err != nil {
				done <- result{err: err}
				return
			}
			f, ok := res.(*tg.UploadFile)
			if !ok || f == nil || int64(len(f.Bytes)) != min(int64(limit), a.Size-off) {
				done <- result{err: io.ErrUnexpectedEOF}
				return
			}
			done <- result{data: f.Bytes}
		})
		return done
	}
	var pending []<-chan result
	next := offset
	for next < a.Size || len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		for next < a.Size && len(pending) < 2 {
			limit := part
			if next == 0 && !single {
				limit = 1024
			}
			for next%int64(limit) != 0 {
				limit /= 2
			}
			pending = append(pending, request(next, limit))
			next += int64(limit)
			// Confirm the file reference and publish the first checkpoint before
			// any speculative RPC on multi-part transfers.
			if next == 1024 {
				break
			}
		}
		r := <-pending[0]
		pending = pending[1:]
		if r.err != nil {
			return r.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if n, err := out.Write(r.data); err != nil {
			return err
		} else if n != len(r.data) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func attachmentMediaID(media tg.MessageMediaClass) int64 {
	switch m := media.(type) {
	case *tg.MessageMediaPhoto:
		if p, ok := m.Photo.(*tg.Photo); ok {
			return p.ID
		}
	case *tg.MessageMediaDocument:
		if d, ok := m.Document.(*tg.Document); ok {
			return d.ID
		}
	}
	return 0
}
