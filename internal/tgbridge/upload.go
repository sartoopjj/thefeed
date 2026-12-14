package tgbridge

import (
	"context"
	"crypto/md5" // Telegram's inputFile wire format requires this checksum.
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/sync/errgroup"
)

type UploadProgress func(int64) error

type uploadWireProgressKey struct{}
type uploadPartProgressKey struct{}

func WithUploadWireProgress(ctx context.Context, report func(int64)) context.Context {
	return context.WithValue(ctx, uploadWireProgressKey{}, report)
}

const uploadPartSize = 4 * 1024
const uploadPartWindow = 2
const uploadWireProgressInterval = 300 * time.Millisecond

func uploadFileParts(ctx context.Context, save func(context.Context, *tg.UploadSaveFilePartRequest) (bool, error), name string, data []byte, report UploadProgress) (*tg.InputFile, error) {
	fileID, err := crypto.RandInt64(crypto.DefaultRand())
	if err != nil {
		return nil, err
	}
	if report != nil {
		if err := report(0); err != nil {
			return nil, err
		}
	}
	parts := (len(data) + uploadPartSize - 1) / uploadPartSize
	var confirmed int64
	var mu sync.Mutex
	wire, _ := ctx.Value(uploadWireProgressKey{}).(func(int64))
	inFlight := make(map[int]int64, uploadPartWindow)
	var lastWire int64
	var lastWireAt time.Time
	var wireTimer *time.Timer
	group, partCtx := errgroup.WithContext(ctx)
	group.SetLimit(uploadPartWindow)
	publishWire := func() {
		if partCtx.Err() != nil {
			return
		}
		estimate := confirmed
		for _, n := range inFlight {
			estimate += n
		}
		if estimate > lastWire {
			lastWire = estimate
			lastWireAt = time.Now()
			wire(estimate)
		}
	}
	for index := 0; index < parts && partCtx.Err() == nil; index++ {
		group.Go(func() error {
			offset := index * uploadPartSize
			body := data[offset:min(len(data), offset+uploadPartSize)]
			req := &tg.UploadSaveFilePartRequest{FileID: fileID, FilePart: index, Bytes: body}
			sendCtx := partCtx
			if wire != nil {
				sendCtx = context.WithValue(partCtx, uploadPartProgressKey{}, func(sent, total int) {
					mu.Lock()
					defer mu.Unlock()
					if partCtx.Err() != nil {
						return
					}
					bytes := min(int64(len(body)-1), int64(len(body))*int64(sent)/int64(total))
					if bytes <= inFlight[index] {
						return
					}
					inFlight[index] = bytes
					if wireTimer != nil {
						return
					}
					if delay := time.Until(lastWireAt.Add(uploadWireProgressInterval)); delay > 0 {
						wireTimer = time.AfterFunc(delay, func() {
							mu.Lock()
							defer mu.Unlock()
							wireTimer = nil
							publishWire()
						})
					} else {
						publishWire()
					}
				})
			}
			for {
				if err := partCtx.Err(); err != nil {
					return err
				}
				ok, err := save(sendCtx, req)
				if transient, err := tgerr.FloodWait(partCtx, err); transient {
					continue
				} else if err != nil {
					return err
				}
				if !ok {
					return errors.New("Telegram declined the upload part")
				}
				break
			}
			if report == nil && wire == nil {
				return nil
			}
			mu.Lock()
			defer mu.Unlock()
			if err := partCtx.Err(); err != nil {
				return err
			}
			confirmed += int64(len(body))
			delete(inFlight, index)
			lastWire = max(lastWire, confirmed)
			if report != nil {
				return report(confirmed)
			}
			return nil
		})
	}
	err = group.Wait()
	mu.Lock()
	if wireTimer != nil {
		wireTimer.Stop()
	}
	mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sum := md5.Sum(data)
	return &tg.InputFile{ID: fileID, Parts: parts, Name: name, MD5Checksum: hex.EncodeToString(sum[:])}, nil
}

// SendFile uploads bytes through the current Telegram connection and sends
// them as a document, preserving the original file.
func (b *Bridge) SendFile(ctx context.Context, peer Peer, name, mimeType, caption string, data []byte, randomID int64, replyTo int, progress ...UploadProgress) (Sent, error) {
	_, api, err := b.snapshot()
	if err != nil {
		return Sent{}, err
	}
	name = attachmentName(name, "attachment")
	var report UploadProgress
	if len(progress) > 0 {
		report = progress[0]
	}
	file, err := uploadFileParts(ctx, api.UploadSaveFilePart, name, data, report)
	if err != nil {
		return Sent{}, err
	}
	// Cancellation may arrive while the final part acknowledgement is in flight.
	// Only send the message if the upload request is still active.
	if err := ctx.Err(); err != nil {
		return Sent{}, err
	}
	media := &tg.InputMediaUploadedDocument{
		File: file, MimeType: mimeType,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}},
	}
	media.SetForceFile(true)
	req := &tg.MessagesSendMediaRequest{Peer: peer.inputPeer(), Media: media, Message: caption, RandomID: randomID}
	if replyTo > 0 {
		req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: replyTo})
	}
	for delay := time.Second; ; delay *= 2 {
		updates, err := api.MessagesSendMedia(ctx, req)
		if err == nil {
			return sentMessage(updates, randomID), nil
		}
		// While an earlier send with this ID is still running, Telegram
		// returns RANDOM_ID_DUPLICATE. Ask again for the same result.
		if !tgerr.Is(err, "RANDOM_ID_DUPLICATE") || delay > 8*time.Second {
			return Sent{}, err
		}
		select {
		case <-ctx.Done():
			return Sent{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}
