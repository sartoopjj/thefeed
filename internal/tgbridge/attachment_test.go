package tgbridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

func TestAttachmentPolicy(t *testing.T) {
	for _, tc := range []string{"ordinary", "protected group", "protected message", "view timer", "auto delete", "different peer", "different message", "missing group"} {
		t.Run(tc, func(t *testing.T) {
			peer := Peer{Kind: PeerChannel, ID: 7}
			photo := &tg.MessageMediaPhoto{}
			photo.SetPhoto(&tg.Photo{ID: 99, Sizes: []tg.PhotoSizeClass{
				&tg.PhotoSize{Type: "x", Size: 2000, W: 640, H: 360},
				&tg.PhotoSize{Type: "s", Size: 100},
				&tg.PhotoSize{Type: "m", Size: 0},
				&tg.PhotoSizeProgressive{Type: "y", Sizes: []int{50, 102401}},
				&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1}},
			}})
			msg := &tg.Message{ID: 4, PeerID: &tg.PeerChannel{ChannelID: 7}}
			msg.SetMedia(photo)
			channel := &tg.Channel{ID: 7}
			res := &tg.MessagesChannelMessages{Messages: []tg.MessageClass{msg}, Chats: []tg.ChatClass{channel}}
			switch tc {
			case "protected group":
				channel.Noforwards = true
			case "protected message":
				msg.Noforwards = true
			case "view timer":
				photo.SetTTLSeconds(1)
			case "auto delete":
				msg.SetTTLPeriod(60)
			case "different peer":
				peer.ID = 8
			case "different message":
				msg.ID++
			case "missing group":
				res.Chats = nil
			}
			a, err := messageAttachment(res, peer, 4)
			if tc != "ordinary" {
				if !errors.Is(err, ErrAttachmentUnavailable) {
					t.Fatalf("expected restriction, got %v", err)
				}
				return
			}
			if err != nil || a.Size != 100 || a.location.(*tg.InputPhotoFileLocation).ThumbSize != "s" {
				t.Fatalf("photo: %+v %v", a, err)
			}
			history, _ := messageFrom(msg, nil)
			if len(history.PhotoQualities) != 3 || history.PhotoQualities[1] != (PhotoQuality{ID: "x", Width: 640, Height: 360, Size: 2000}) {
				t.Fatalf("available photo qualities: %+v", history.PhotoQualities)
			}
			large, err := a.selectPhotoQuality("y")
			if err != nil || large.Size != 102401 || large.location.(*tg.InputPhotoFileLocation).ThumbSize != "y" || a.Size != 100 {
				t.Fatalf("selected photo quality: %+v %v", large, err)
			}
			if _, err := a.selectPhotoQuality("i"); !errors.Is(err, ErrAttachmentUnavailable) {
				t.Fatal("selected an embedded preview")
			}
			if history.MediaSize != a.Size {
				t.Fatalf("history size %d", history.MediaSize)
			}
			if history.MediaWidth != 640 || history.MediaHeight != 360 {
				t.Fatalf("history dimensions %dx%d", history.MediaWidth, history.MediaHeight)
			}
		})
	}
}

func TestAttachmentDocumentTransfer(t *testing.T) {
	body := bytes.Repeat([]byte("abcdefg"), 20000)
	doc := &tg.Document{ID: 42, AccessHash: 77, FileReference: []byte("fresh"), DCID: 4, Size: int64(len(body)), MimeType: "application/pdf", Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "../files/گزارش.pdf"}}}
	media := &tg.MessageMediaDocument{}
	media.SetDocument(doc)
	msg := &tg.Message{ID: 6, PeerID: &tg.PeerUser{UserID: 10}}
	msg.SetMedia(media)
	a, err := messageAttachment(&tg.MessagesMessages{Messages: []tg.MessageClass{msg}}, Peer{ID: 10, Kind: PeerUser}, 6)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "گزارش.pdf" || a.MIME != "application/pdf" || a.dc != 4 {
		t.Fatalf("metadata %+v", a)
	}
	var out bytes.Buffer
	get := func(_ context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		loc := req.Location.(*tg.InputDocumentFileLocation)
		if req.Offset%int64(req.Limit) != 0 || loc.ID != doc.ID || !bytes.Equal(loc.FileReference, doc.FileReference) {
			t.Error(req)
		}
		end := min(len(body), int(req.Offset)+req.Limit)
		return &tg.UploadFile{Bytes: body[req.Offset:end]}, nil
	}
	if err := a.streamFrom(context.Background(), get, &out, 0); err != nil || !bytes.Equal(body, out.Bytes()) {
		t.Fatalf("incomplete document %v", err)
	}
	short := func(context.Context, *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		return &tg.UploadFile{Bytes: []byte{1}}, nil
	}
	if err := a.streamFrom(context.Background(), short, io.Discard, 0); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("accepted partial file: %v", err)
	}
}

func TestSmallAttachmentSingleRequest(t *testing.T) {
	for _, size := range []int{1, 1024, 1025, 2048, 4095, 4096, 4097, 8192, 9100, 16383, 16384} {
		a := Attachment{Size: int64(size)}
		var calls atomic.Int32
		body := bytes.Repeat([]byte{0xab}, size)
		var out bytes.Buffer
		get := func(_ context.Context, r *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
			calls.Add(1)
			if r.Offset != 0 || r.Limit < size || r.Limit > 16384 || r.Limit < 1024 || r.Limit&(r.Limit-1) != 0 || (r.Limit > 1024 && r.Limit/2 >= size) || r.Precise != (r.Limit < 4096) {
				t.Errorf("size %d: offset %d limit %d precise %t", size, r.Offset, r.Limit, r.Precise)
			}
			return &tg.UploadFile{Bytes: body[r.Offset:min(a.Size, r.Offset+int64(r.Limit))]}, nil
		}
		if err := a.streamFrom(t.Context(), get, &out, 0); err != nil || calls.Load() != 1 || !bytes.Equal(out.Bytes(), body) {
			t.Errorf("size %d: %d calls, %v", size, calls.Load(), err)
		}
	}
}

func TestSmallAttachmentRejectInvalidReply(t *testing.T) {
	a := Attachment{Size: 9100}
	for _, res := range []tg.UploadFileClass{nil, (*tg.UploadFile)(nil), &tg.UploadFileCDNRedirect{}, &tg.UploadFile{Bytes: make([]byte, 9099)}, &tg.UploadFile{Bytes: make([]byte, 9101)}} {
		var out bytes.Buffer
		get := func(context.Context, *tg.UploadGetFileRequest) (tg.UploadFileClass, error) { return res, nil }
		if err := a.streamFrom(t.Context(), get, &out, 0); !errors.Is(err, io.ErrUnexpectedEOF) || out.Len() != 0 {
			t.Fatal(err, out.Len())
		}
	}
}

func TestSmallAttachmentCancelAndResume(t *testing.T) {
	body := bytes.Repeat([]byte("abcdefg"), 1300)
	a := Attachment{Size: int64(len(body))}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out bytes.Buffer
	err := a.streamFrom(ctx, func(context.Context, *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		cancel()
		return &tg.UploadFile{Bytes: body}, nil
	}, &out, 0)
	if !errors.Is(err, context.Canceled) || out.Len() != 0 {
		t.Fatal(err, out.Len())
	}
	for start := 1024; start < len(body); start += 1024 {
		out.Reset()
		out.Write(body[:start])
		err := a.streamFrom(t.Context(), func(_ context.Context, r *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
			if r.Offset < int64(start) || r.Offset%int64(r.Limit) != 0 {
				t.Errorf("invalid offset %d", r.Offset)
			}
			return &tg.UploadFile{Bytes: body[r.Offset:min(a.Size, r.Offset+int64(r.Limit))]}, nil
		}, &out, int64(start))
		if err != nil || !bytes.Equal(body, out.Bytes()) {
			t.Fatal(start, err)
		}
	}
}

type partialAttachmentWriter struct{ err error }

func (w partialAttachmentWriter) Write(b []byte) (int, error) {
	return len(b) - 1, w.err
}

func TestSmallAttachmentWriteAndCancellationErrors(t *testing.T) {
	a := Attachment{Size: 9100}
	var calls atomic.Int32
	get := func(context.Context, *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		calls.Add(1)
		return &tg.UploadFile{Bytes: make([]byte, a.Size)}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := a.streamFrom(ctx, get, io.Discard, 0); !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatal(err, calls.Load())
	}
	for _, cause := range []error{nil, io.ErrClosedPipe} {
		want := cause
		if want == nil {
			want = io.ErrShortWrite
		}
		if err := a.streamFrom(t.Context(), get, partialAttachmentWriter{cause}, 0); !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal(calls.Load())
	}
}

func TestLargerAttachmentFirstCheckpoint(t *testing.T) {
	for _, size := range []int{16385, 65536, 1048576} {
		var out bytes.Buffer
		var calls atomic.Int32
		get := func(_ context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
			if calls.Add(1) == 1 && (req.Limit != 1024 || req.Offset != 0) {
				t.Errorf("first progress checkpoint requested %d bytes", req.Limit)
			}
			if req.Offset%int64(req.Limit) != 0 || req.Limit >= size || req.Limit%1024 != 0 || (req.Limit%4096 != 0 && !req.Precise) {
				t.Errorf("size %d, request %+v", size, req)
			}
			return &tg.UploadFile{Bytes: make([]byte, min(req.Limit, size-int(req.Offset)))}, nil
		}
		a := Attachment{Size: int64(size)}
		if err := a.streamFrom(t.Context(), get, &out, 0); err != nil || calls.Load() < 2 || out.Len() != size {
			t.Fatalf("size %d: calls %d, received %d, error %v", size, calls.Load(), out.Len(), err)
		}
	}
}

func TestDownloadPrivateAttachment(t *testing.T) {
	for _, locked := range []bool{false, true} {
		b := NewBridge()
		b.client = telegram.NewClient(1, "fixture", telegram.Options{})
		media := &tg.MessageMediaDocument{}
		media.SetDocument(&tg.Document{ID: 40, Size: 3, MimeType: "application/pdf"})
		msg := &tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: 10}}
		msg.SetMedia(media)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		messageStarted, policyStarted := make(chan struct{}), make(chan struct{})
		var checked atomic.Bool
		b.api = tg.NewClient(uploadTestInvoker(func(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
			var reply bin.Encoder
			switch req := in.(type) {
			case *tg.MessagesGetMessagesRequest:
				close(messageStarted)
				select {
				case <-policyStarted:
				case <-ctx.Done():
					return ctx.Err()
				}
				reply = &tg.MessagesMessages{Messages: []tg.MessageClass{msg}}
			case *tg.UsersGetFullUserRequest:
				p := req.ID.(*tg.InputUser)
				if p.UserID != 10 || p.AccessHash != 99 {
					return errors.New("wrong user")
				}
				close(policyStarted)
				select {
				case <-messageStarted:
				case <-ctx.Done():
					return ctx.Err()
				}
				checked.Store(true)
				reply = &tg.UsersUserFull{FullUser: tg.UserFull{ID: 10, NoforwardsPeerEnabled: locked}}
			case *tg.UploadGetFileRequest:
				if locked || !checked.Load() {
					return errors.New("file requested before permission granted")
				}
				reply = &tg.UploadFile{Type: &tg.StorageFilePdf{}, Bytes: []byte("PDF")}
			default:
				return errors.New("unexpected RPC")
			}
			var buf bin.Buffer
			if err := reply.Encode(&buf); err != nil {
				return err
			}
			return out.Decode(&buf)
		}))
		var out bytes.Buffer
		err := b.DownloadAttachment(ctx, Peer{Kind: PeerUser, ID: 10, AccessHash: 99}, 5, func(*Attachment) (io.Writer, error) {
			if locked {
				t.Fatal("protected file offered")
			}
			return &out, nil
		})
		if locked {
			if !errors.Is(err, ErrAttachmentUnavailable) {
				t.Fatal(err)
			}
		} else if err != nil || out.String() != "PDF" {
			t.Fatalf("download: %q %v", out.String(), err)
		}
	}
}

func TestAttachmentResolvesMinimalChannelBeforeTransfer(t *testing.T) {
	b, mock := mockBridge(t)
	peer := Peer{Kind: PeerChannel, ID: 7, AccessHash: 33}
	media := &tg.MessageMediaPhoto{}
	media.SetPhoto(&tg.Photo{ID: 99, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x", Size: 102401}}})
	msg := &tg.Message{ID: 4, PeerID: &tg.PeerChannel{ChannelID: 7}}
	msg.SetMedia(media)
	mock.ExpectFunc(func(in bin.Encoder) {
		req := in.(*tg.ChannelsGetMessagesRequest)
		channel := req.Channel.(*tg.InputChannel)
		if channel.ChannelID != 7 || channel.AccessHash != 33 || req.ID[0].(*tg.InputMessageID).ID != 4 {
			t.Error(req)
		}
	}).ThenResult(&tg.MessagesChannelMessages{Messages: []tg.MessageClass{msg}, Chats: []tg.ChatClass{&tg.Channel{ID: 7, Min: true, Photo: &tg.ChatPhotoEmpty{}}}})
	mock.ExpectFunc(func(in bin.Encoder) {
		if _, ok := in.(*tg.ChannelsGetChannelsRequest); !ok {
			t.Fatalf("expected channel settings, got %T", in)
		}
	}).ThenResult(&tg.MessagesChats{Chats: []tg.ChatClass{&tg.Channel{ID: 7, Photo: &tg.ChatPhotoEmpty{}}}})
	decline := errors.New("destination unavailable")
	err := b.DownloadAttachment(t.Context(), peer, 4, func(a *Attachment) (io.Writer, error) {
		if a.Size != 102401 {
			t.Fatal(a.Size)
		}
		return nil, decline
	})
	if !errors.Is(err, decline) {
		t.Fatal(err)
	}
}

func TestAttachmentResumeOffsets(t *testing.T) {
	body := make([]byte, 140003)
	for i := range body {
		body[i] = byte(i % 251)
	}
	a := Attachment{Size: int64(len(body))}
	var out bytes.Buffer
	dropped := errors.New("tunnel disconnected")
	read := func(_ context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		if req.Offset%int64(req.Limit) != 0 {
			t.Errorf("unexpected range: offset %d limit %d", req.Offset, req.Limit)
		}
		return &tg.UploadFile{Bytes: body[req.Offset:min(a.Size, req.Offset+int64(req.Limit))]}, nil
	}
	err := a.streamFrom(t.Context(), func(ctx context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		if req.Offset > 0 {
			return nil, dropped
		}
		return read(ctx, req)
	}, &out, 0)
	if !errors.Is(err, dropped) || out.Len() == 0 {
		t.Fatalf("partial transfer: %d bytes, %v", out.Len(), err)
	}
	for _, start := range []int{out.Len(), 1024, len(body)} {
		out.Reset()
		out.Write(body[:start])
		if err := a.streamFrom(t.Context(), read, &out, int64(start)); err != nil || !bytes.Equal(out.Bytes(), body) {
			t.Fatalf("resuming at %d: %v", start, err)
		}
	}
	for _, invalid := range []int64{-1, 100, a.Size + 1} {
		if err := a.streamFrom(t.Context(), read, &out, invalid); err == nil {
			t.Fatalf("accepted invalid offset %d", invalid)
		}
	}
}

func TestAttachmentReadAhead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	a := Attachment{Size: 116020}
	first, second := make(chan struct{}), make(chan struct{})
	var firstWritten atomic.Bool
	var inflight, peak atomic.Int32
	body := make([]byte, a.Size)
	for i := range body {
		body[i] = byte(i % 251)
	}
	get := func(ctx context.Context, r *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
		active := inflight.Add(1)
		defer inflight.Add(-1)
		for old := peak.Load(); active > old && !peak.CompareAndSwap(old, active); old = peak.Load() {
		}
		if r.Offset == 4096 {
			close(first)
			select {
			case <-second:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			firstWritten.Store(true)
		} else if r.Offset == 8192 {
			select {
			case <-first:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			close(second)
		}
		return &tg.UploadFile{Bytes: body[r.Offset:min(a.Size, r.Offset+int64(r.Limit))]}, nil
	}
	var out bytes.Buffer
	err := a.streamFrom(ctx, get, &out, 0)
	if err != nil || !firstWritten.Load() || !bytes.Equal(body, out.Bytes()) || peak.Load() != 2 || inflight.Load() != 0 {
		t.Fatal(err, out.Len(), peak.Load(), inflight.Load())
	}
}

func TestVideoPreviewDimensions(t *testing.T) {
	doc := &tg.MessageMediaDocument{}
	doc.SetDocument(&tg.Document{Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeVideo{W: 720, H: 1280}}})
	m := &tg.Message{ID: 1}
	m.SetMedia(doc)
	got, _ := messageFrom(m, nil)
	if got.MediaWidth != 720 || got.MediaHeight != 1280 {
		t.Fatal(got.MediaWidth, got.MediaHeight)
	}
}

func TestAttachmentReadAheadFailure(t *testing.T) {
	for _, cancelParent := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		second := make(chan struct{})
		done := make(chan struct{})
		var out bytes.Buffer
		a := Attachment{Size: 116020}
		get := func(ctx context.Context, r *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
			switch r.Offset {
			case 0:
				return &tg.UploadFile{Bytes: make([]byte, 1024)}, nil
			case 1024:
				select {
				case <-second:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				if cancelParent {
					cancel()
					return nil, ctx.Err()
				}
				return &tg.UploadFile{Bytes: make([]byte, 4)}, nil
			case 2048:
				defer close(done)
				close(second)
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				t.Error("unexpected speculative range")
				return nil, io.ErrUnexpectedEOF
			}
		}
		err := a.streamFrom(ctx, get, &out, 0)
		cancel()
		want := io.ErrUnexpectedEOF
		if cancelParent {
			want = context.Canceled
		}
		if !errors.Is(err, want) || out.Len() != 1024 {
			t.Fatal(err, out.Len())
		}
		select {
		case <-done:
		default:
			t.Fatal("outstanding RPC after return")
		}
	}
}
