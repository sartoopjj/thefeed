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
	"github.com/gotd/td/tgerr"
)

func TestSavedAttachmentReference(t *testing.T) {
	for _, name := range []string{"unchanged", "edited", "deleted", "now protected", "protected message", "protected peer", "unknown self", "auto delete", "view once", "expired reference"} {
		t.Run(name, func(t *testing.T) {
			b := NewBridge()
			b.client = telegram.NewClient(1, "fixture", telegram.Options{})
			peer := Peer{Kind: PeerUser, ID: 7, Self: true}
			photo := &tg.MessageMediaPhoto{}
			photo.SetPhoto(&tg.Photo{ID: 8, FileReference: []byte("history"), Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "s", Size: 3}}})
			msg := &tg.Message{ID: 9, Out: true, PeerID: &tg.PeerUser{UserID: peer.ID}}
			msg.SetMedia(photo)
			switch name {
			case "protected message":
				msg.Noforwards = true
			case "auto delete":
				msg.SetTTLPeriod(60)
			case "view once":
				photo.SetTTLSeconds(1)
			}
			var liveChecks, policies, stateCalls, downloads atomic.Int32
			b.api = tg.NewClient(uploadTestInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				var reply bin.Encoder
				switch r := in.(type) {
				case *tg.UpdatesGetStateRequest:
					pts := 11
					if stateCalls.Add(1) > 1 && (name == "edited" || name == "deleted" || name == "now protected") {
						pts++
					}
					reply = &tg.UpdatesState{Pts: pts, Date: 12, Seq: 13}
				case *tg.MessagesGetHistoryRequest:
					reply = &tg.MessagesMessages{Messages: []tg.MessageClass{msg}, Users: []tg.UserClass{&tg.User{ID: peer.ID, Self: name != "unknown self"}}}
				case *tg.MessagesGetMessagesRequest:
					liveChecks.Add(1)
					if name == "deleted" {
						reply = &tg.MessagesMessages{}
					} else {
						fresh := *photo
						p := *photo.Photo.(*tg.Photo)
						p.FileReference = []byte("fresh")
						fresh.SetPhoto(&p)
						current := *msg
						current.Noforwards = name == "now protected" || current.Noforwards
						current.SetMedia(&fresh)
						reply = &tg.MessagesMessages{Messages: []tg.MessageClass{&current}}
					}
				case *tg.UsersGetFullUserRequest:
					policies.Add(1)
					reply = &tg.UsersUserFull{FullUser: tg.UserFull{ID: peer.ID}}
				case *tg.UploadGetFileRequest:
					ref := r.Location.(*tg.InputPhotoFileLocation).FileReference
					if downloads.Add(1) == 1 && name == "expired reference" {
						if string(ref) != "history" {
							t.Error("did not try history reference")
						}
						return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
					}
					want := "fresh"
					if name == "unchanged" {
						want = "history"
					}
					if string(ref) != want {
						t.Errorf("file reference = %q, want %q", ref, want)
					}
					reply = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte("img")}
				default:
					return errors.New("unexpected RPC")
				}
				var buf bin.Buffer
				if err := reply.Encode(&buf); err != nil {
					return err
				}
				return out.Decode(&buf)
			}))
			ctx := t.Context()
			if _, err := b.State(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := b.History(ctx, peer, 15, 0, 0); err != nil {
				t.Fatal(err)
			}
			if name == "edited" || name == "deleted" || name == "now protected" {
				if _, err := b.State(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if name == "unchanged" {
				b.attachmentRefs.historyStarted = time.Now().Add(-2 * time.Minute)
			}
			if name == "protected peer" {
				peer.Protected = true
			}
			var output bytes.Buffer
			starts := 0
			begin := func(*Attachment) (io.Writer, int64, error) {
				starts++
				return &output, 0, nil
			}
			err := b.DownloadAttachmentFrom(ctx, peer, msg.ID, begin)
			switch name {
			case "deleted", "now protected", "protected message", "protected peer", "auto delete", "view once":
				if !errors.Is(err, ErrAttachmentUnavailable) || starts != 0 || downloads.Load() != 0 {
					t.Fatalf("restricted download attempted: %d calls, error %v", downloads.Load(), err)
				}
				return
			case "expired reference":
				if !tgerr.Is(err, "FILE_REFERENCE_EXPIRED") || output.Len() != 0 {
					t.Fatalf("expired reference outcome: %q, %v", output.String(), err)
				}
				err = b.DownloadAttachmentFrom(ctx, peer, msg.ID, begin)
			}
			if err != nil || output.String() != "img" {
				t.Fatalf("download: %q %v", output.String(), err)
			}
			if name == "unchanged" && (liveChecks.Load() != 0 || stateCalls.Load() != 1) {
				t.Fatal("cached Saved Messages reference caused a redundant lookup")
			}
			if name == "unknown self" && (liveChecks.Load() != 1 || policies.Load() != 1) {
				t.Fatal("caller-supplied self flag bypassed a fresh private-chat policy check")
			}
			if name != "unchanged" && name != "unknown self" && liveChecks.Load() != 1 {
				t.Fatalf("fresh lookups: %d", liveChecks.Load())
			}
		})
	}
}

func TestSavedAttachmentFreshLookupSkipsFullUser(t *testing.T) {
	for _, name := range []string{"own file", "protected", "timed", "deleted"} {
		t.Run(name, func(t *testing.T) {
			b := NewBridge()
			b.client = telegram.NewClient(1, "fixture", telegram.Options{})
			peer := Peer{Kind: PeerUser, ID: 18}
			msg := &tg.Message{ID: 8, PeerID: &tg.PeerUser{UserID: peer.ID}}
			media := &tg.MessageMediaDocument{}
			media.SetDocument(&tg.Document{ID: 21, Size: 16384, MimeType: "application/octet-stream"})
			msg.SetMedia(media)
			msg.Noforwards = name == "protected"
			if name == "timed" {
				msg.SetTTLPeriod(60)
			}
			var raw tg.MessageClass = msg
			if name == "deleted" {
				raw = &tg.MessageEmpty{ID: msg.ID}
			}
			var fullUserCalls atomic.Int32
			b.api = tg.NewClient(uploadTestInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
				var reply bin.Encoder
				switch in.(type) {
				case *tg.MessagesGetHistoryRequest:
					reply = &tg.MessagesMessages{Users: []tg.UserClass{&tg.User{ID: peer.ID, Self: true}}}
				case *tg.MessagesGetMessagesRequest:
					reply = &tg.MessagesMessages{Messages: []tg.MessageClass{raw}}
				case *tg.UsersGetFullUserRequest:
					fullUserCalls.Add(1)
					reply = &tg.UsersUserFull{FullUser: tg.UserFull{ID: peer.ID}}
				default:
					return errors.New("unexpected RPC")
				}
				var buf bin.Buffer
				if err := reply.Encode(&buf); err != nil {
					return err
				}
				return out.Decode(&buf)
			}))
			if _, err := b.History(t.Context(), peer, 1, 0, 0); err != nil {
				t.Fatal(err)
			}
			_, api, _ := b.snapshot()
			got, err := b.resolveAttachmentForDownload(t.Context(), api, peer, msg.ID)
			if name == "own file" {
				if err != nil || got.Size != 16384 {
					t.Fatalf("attachment: %v, error %v", got, err)
				}
			} else if !errors.Is(err, ErrAttachmentUnavailable) {
				t.Fatalf("attachment: %v, error %v", got, err)
			}
			if fullUserCalls.Load() != 0 {
				t.Fatal("looked up private-chat permissions for verified Saved Messages")
			}
		})
	}
}

func TestChatAttachmentReferenceUsesKnownPolicy(t *testing.T) {
	peers := []struct {
		name string
		peer Peer
		raw  tg.PeerClass
	}{
		{"private", Peer{Kind: PeerUser, ID: 7}, &tg.PeerUser{UserID: 7}},
		{"bot", Peer{Kind: PeerBot, ID: 7}, &tg.PeerUser{UserID: 7}},
		{"group", Peer{Kind: PeerGroup, ID: 7}, &tg.PeerChat{ChatID: 7}},
		{"supergroup", Peer{Kind: PeerGroup, ID: 7, AccessHash: 10}, &tg.PeerChannel{ChannelID: 7}},
		{"channel", Peer{Kind: PeerChannel, ID: 7, AccessHash: 10}, &tg.PeerChannel{ChannelID: 7}},
	}
	for _, spec := range peers {
		for _, scenario := range []string{"unchanged", "known protection", "known deletion"} {
			t.Run(spec.name+"/"+scenario, func(t *testing.T) {
				b := NewBridge()
				b.client = telegram.NewClient(1, "fixture", telegram.Options{})
				peer := spec.peer
				photo := &tg.MessageMediaPhoto{}
				photo.SetPhoto(&tg.Photo{ID: 8, FileReference: []byte("history"), Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "s", Size: 3}}})
				msg := &tg.Message{ID: 9, PeerID: spec.raw}
				msg.SetMedia(photo)
				locked := scenario == "known protection"
				var checks, fresh, files atomic.Int32
				channel := func(protected bool) *tg.Channel {
					return &tg.Channel{ID: peer.ID, Noforwards: protected, Photo: &tg.ChatPhotoEmpty{}}
				}
				group := func(protected bool) *tg.Chat {
					return &tg.Chat{ID: peer.ID, Noforwards: protected, Photo: &tg.ChatPhotoEmpty{}}
				}
				b.api = tg.NewClient(uploadTestInvoker(func(_ context.Context, in bin.Encoder, out bin.Decoder) error {
					var reply bin.Encoder
					switch r := in.(type) {
					case *tg.UpdatesGetStateRequest:

						reply = &tg.UpdatesState{Pts: 41, Date: 12, Seq: 13}
					case *tg.MessagesGetHistoryRequest:
						switch {
						case peer.ChannelBased():
							reply = &tg.MessagesChannelMessages{Pts: 41, Messages: []tg.MessageClass{msg}, Chats: []tg.ChatClass{channel(false)}}
						case peer.Kind == PeerGroup:
							reply = &tg.MessagesMessages{Messages: []tg.MessageClass{msg}, Chats: []tg.ChatClass{group(false)}}
						default:
							reply = &tg.MessagesMessages{Messages: []tg.MessageClass{msg}}
						}
					case *tg.MessagesGetChatsRequest:
						checks.Add(1)
						reply = &tg.MessagesChats{Chats: []tg.ChatClass{group(locked)}}
					case *tg.UsersGetFullUserRequest:
						checks.Add(1)
						reply = &tg.UsersUserFull{FullUser: tg.UserFull{ID: peer.ID, NoforwardsPeerEnabled: locked}}
					case *tg.MessagesGetMessagesRequest, *tg.ChannelsGetMessagesRequest:
						fresh.Add(1)
						if scenario == "known deletion" {
							result := &tg.MessagesMessages{}
							if peer.ChannelBased() {
								result.Chats = []tg.ChatClass{channel(false)}
							} else if peer.Kind == PeerGroup {
								result.Chats = []tg.ChatClass{group(false)}
							}
							reply = result
							break
						}
						copy := *msg
						freshPhoto := *photo
						p := *photo.Photo.(*tg.Photo)
						p.FileReference = []byte("fresh")
						freshPhoto.SetPhoto(&p)
						copy.SetMedia(&freshPhoto)
						var chats []tg.ChatClass
						if peer.ChannelBased() {
							chats = []tg.ChatClass{channel(locked)}
						} else if peer.Kind == PeerGroup {
							chats = []tg.ChatClass{group(locked)}
						}
						reply = &tg.MessagesMessages{Messages: []tg.MessageClass{&copy}, Chats: chats}
					case *tg.UploadGetFileRequest:
						files.Add(1)
						if got := string(r.Location.(*tg.InputPhotoFileLocation).FileReference); got != "history" {
							t.Errorf("expected a recent history reference, got %q", got)
						}
						reply = &tg.UploadFile{Type: &tg.StorageFileJpeg{}, Bytes: []byte("img")}
					default:
						return errors.New("unexpected RPC")
					}
					var buf bin.Buffer
					if err := reply.Encode(&buf); err != nil {
						return err
					}
					return out.Decode(&buf)
				}))
				ctx := t.Context()
				if !peer.ChannelBased() {
					if _, err := b.State(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := b.History(ctx, peer, 15, 0, 0); err != nil {
					t.Fatal(err)
				}
				if b.attachmentRefs.files[attachmentRefKey{msg: msg.ID}] == nil {
					t.Fatal("live history did not seed the reference")
				}
				if peer.Kind == PeerUser || peer.Kind == PeerBot {
					b.applyAttachmentPolicy(b.api, peer, time.Now(), true)
				}
				switch scenario {
				case "known protection":
					b.invalidateAttachmentPeer(b.api, mappedPeerKey(peer))
				case "known deletion":
					ch := int64(0)
					if peer.ChannelBased() {
						ch = peer.ID
					}
					b.invalidateAttachmentChanges(b.api, &Changes{Deleted: []Deletion{{ChannelID: ch, IDs: []int{msg.ID}}}})
				}
				var sink bytes.Buffer
				opened := false
				err := b.DownloadAttachmentFrom(ctx, peer, msg.ID, func(*Attachment) (io.Writer, int64, error) {
					opened = true
					return &sink, 0, nil
				})
				if scenario != "unchanged" {
					if !errors.Is(err, ErrAttachmentUnavailable) || opened || files.Load() != 0 {
						t.Fatalf("revoked reference used: opened=%t files=%d err=%v", opened, files.Load(), err)
					}
					return
				}
				if err != nil || sink.String() != "img" || fresh.Load() != 0 || checks.Load() != 0 {
					t.Fatalf("download: %q, fresh=%d, policy checks=%d, error=%v", sink.String(), fresh.Load(), checks.Load(), err)
				}
			})
		}
	}
}
