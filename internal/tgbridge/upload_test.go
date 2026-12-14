package tgbridge

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

type uploadTestInvoker func(context.Context, bin.Encoder, bin.Decoder) error

func (f uploadTestInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return f(ctx, input, output)
}

func TestSendFile(t *testing.T) {
	b, mock := mockBridge(t)
	data := bytes.Repeat([]byte{0x9a}, 17000)
	var fileID int64
	var mu sync.Mutex
	b.api = tg.NewClient(uploadTestInvoker(func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		mu.Lock()
		defer mu.Unlock()
		return mock.Invoke(ctx, input, output)
	}))
	seen := map[int]bool{}
	parts := (len(data) + uploadPartSize - 1) / uploadPartSize
	for range parts {
		mock.ExpectFunc(func(in bin.Encoder) {
			req, ok := in.(*tg.UploadSaveFilePartRequest)
			if !ok {
				t.Fatalf("unexpected RPC %T", in)
			}
			i := req.FilePart
			if i < 0 || i >= parts || seen[i] || !bytes.Equal(req.Bytes, data[i*uploadPartSize:min(len(data), (i+1)*uploadPartSize)]) {
				t.Fatalf("invalid upload part %d", i)
			}
			seen[i] = true
			if len(seen) == 1 {
				fileID = req.FileID
			} else if fileID != req.FileID {
				t.Fatal("file ID changed")
			}
		}).ThenResult(&tg.BoolTrue{})
	}
	mock.ExpectFunc(func(in bin.Encoder) {
		req := in.(*tg.MessagesSendMediaRequest)
		doc := req.Media.(*tg.InputMediaUploadedDocument)
		file := doc.File.(*tg.InputFile)
		if file.ID != fileID || file.Parts != parts || file.Name != "test.bin" || !doc.ForceFile ||
			req.RandomID != 123 || req.Message != "caption" || req.ReplyTo.(*tg.InputReplyToMessage).ReplyToMsgID != 17 {
			t.Fatalf("invalid document send: %+v", req)
		}
	}).ThenResult(&tg.UpdateShortSentMessage{ID: 99, Date: 456})
	sent, err := b.SendFile(t.Context(), Peer{Kind: PeerUser, ID: 8}, "../test.bin", "application/octet-stream", "caption", data, 123, 17)
	if err != nil || sent.ID != 99 || sent.Date != 456 {
		t.Fatalf("sent %+v, error %v", sent, err)
	}
}

func TestSendFileWaitsForInFlightDuplicate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, mock := mockBridge(t)
		var fileID int64
		mock.ExpectFunc(func(in bin.Encoder) {
			fileID = in.(*tg.UploadSaveFilePartRequest).FileID
		}).ThenResult(&tg.BoolTrue{})
		check := func(in bin.Encoder) {
			req := in.(*tg.MessagesSendMediaRequest)
			if req.RandomID != 123 || req.Media.(*tg.InputMediaUploadedDocument).File.(*tg.InputFile).ID != fileID {
				t.Fatal("retry changed the message or uploaded file ID")
			}
		}
		mock.ExpectFunc(check).ThenErr(tgerr.New(500, "RANDOM_ID_DUPLICATE"))
		mock.ExpectFunc(check).ThenResult(&tg.UpdateShortSentMessage{ID: 99})
		sent, err := b.SendFile(t.Context(), Peer{Kind: PeerUser, ID: 8}, "file.bin", "application/octet-stream", "", []byte{1}, 123, 0)
		if err != nil || sent.ID != 99 {
			t.Fatalf("sent %+v, error %v", sent, err)
		}
	})
}

func TestSendFileCancelAfterFirstPart(t *testing.T) {
	b, mock := mockBridge(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	mock.ExpectFunc(func(in bin.Encoder) {
		req, ok := in.(*tg.UploadSaveFilePartRequest)
		if !ok || req.FilePart != 0 {
			t.Fatalf("unexpected first upload RPC %T", in)
		}
	}).ThenResult(&tg.BoolTrue{})
	var updates []int64
	_, err := b.SendFile(ctx, Peer{Kind: PeerUser, ID: 8}, "part.bin", "application/octet-stream", "", make([]byte, uploadPartSize), 123, 0,
		func(n int64) error {
			updates = append(updates, n)
			if n > 0 {
				cancel()
			}
			return ctx.Err()
		})
	if !errors.Is(err, context.Canceled) || !slices.Equal(updates, []int64{0, uploadPartSize}) {
		t.Fatalf("progress %v, error %v", updates, err)
	}
}
