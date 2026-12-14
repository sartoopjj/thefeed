package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func jobRequest(t *testing.T, h *telHub, id int, action string, ctx context.Context, download telAttachmentDownloadFrom) telAttachmentStatus {
	t.Helper()
	r := httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"peer":{"kind":"channel","id":"7"},"msgId":%d,"%s":true}`, id, action))).WithContext(ctx)
	w := httptest.NewRecorder()
	h.serveAttachment(w, r, nil, download)
	var s telAttachmentStatus
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &s) != nil {
		t.Fatalf("%s: %d %s", action, w.Code, w.Body.String())
	}
	return s
}

func waitJob(t *testing.T, h *telHub, id int, state string) telAttachmentStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := jobRequest(t, h, id, "statusOnly", context.Background(), nil)
		if s.State == state {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("wanted %s, got %+v", state, s)
		}
		time.Sleep(time.Millisecond * 5)
	}
}

func TestAttachmentJobSurvivesDisconnectAndResumes(t *testing.T) {
	s := newTelTestServer(t)
	defer s.Shutdown()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	release := make(chan struct{})
	offsets := make(chan int64, 2)
	download := func(ctx context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
		call := calls.Add(1)
		w, n, err := begin(&tgbridge.Attachment{Size: 2048, MediaID: 55, Name: "test"})
		if err != nil {
			return err
		}
		offsets <- n
		if call == 1 {
			if _, err = io.WriteString(w, strings.Repeat("a", 1024)); err != nil {
				return err
			}
			select {
			case <-release:
				return io.ErrUnexpectedEOF
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		_, err = io.WriteString(w, strings.Repeat("b", 1024))
		return err
	}
	if st := jobRequest(t, s.tel, 4, "statusOnly", ctx, nil); st.State != "idle" {
		t.Fatal(st)
	}
	if st := jobRequest(t, s.tel, 4, "background", ctx, download); st.State != "loading" {
		t.Fatal(st)
	}
	cancel()
	if n := <-offsets; n != 0 {
		t.Fatal(n)
	}
	st := jobRequest(t, s.tel, 4, "background", context.Background(), download)
	if st.State != "loading" || calls.Load() != 1 {
		t.Fatal(st, calls.Load())
	}
	close(release)
	if st := waitJob(t, s.tel, 4, "retrying"); st.Received != 1024 || st.Total != 2048 {
		t.Fatal(st)
	}
	if st := waitJob(t, s.tel, 4, "ready"); st.Received != 2048 {
		t.Fatal(st)
	}
	if n := <-offsets; n != 1024 {
		t.Fatal(n)
	}
	st = jobRequest(t, s.tel, 4, "background", context.Background(), download)
	if st.State != "ready" || calls.Load() != 2 {
		t.Fatal(st, calls.Load())
	}
	if got := attachmentResponse(t, s.tel, attachmentPeer, 4, true, nil).Body.String(); got != strings.Repeat("a", 1024)+strings.Repeat("b", 1024) {
		t.Fatal("incorrect completed bytes")
	}
}

func TestAttachmentJobPauseAndLifecycle(t *testing.T) {
	for _, action := range []string{"cancel", "clear", "logout", "shutdown", "protected"} {
		t.Run(action, func(t *testing.T) {
			s := newTelTestServer(t)
			ctx := context.Background()
			started, stopped := make(chan struct{}), make(chan struct{})
			download := func(ctx context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
				defer close(stopped)
				w, _, err := begin(&tgbridge.Attachment{Size: 2048, MediaID: 42})
				if err != nil {
					return err
				}
				if _, err = w.Write(make([]byte, 1024)); err != nil {
					return err
				}
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			jobRequest(t, s.tel, 4, "background", ctx, download)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("did not start")
			}
			switch action {
			case "cancel":
				if st := jobRequest(t, s.tel, 4, "cancel", ctx, nil); st.State != "paused" || st.Received != 1024 {
					t.Fatal(st)
				}
			case "clear":
				if err := s.tel.clearCache(); err != nil {
					t.Fatal(err)
				}
			case "logout":
				if err := s.tel.wipeSession(); err != nil {
					t.Fatal(err)
				}
			case "shutdown":
				s.Shutdown()
			case "protected":
				p := attachmentPeer
				p.Protected = true
				s.tel.store().MergeDialogs([]tgbridge.Dialog{{Peer: p}})
			}
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("worker survived", action)
			}
			if action == "cancel" || action == "shutdown" {
				if action == "shutdown" {
					s = newTelTestServerWithAttachmentDir(s)
				}
				offsets := make(chan int64, 1)
				resume := func(_ context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
					w, n, err := begin(&tgbridge.Attachment{Size: 2048, MediaID: 42})
					if err != nil {
						return err
					}
					offsets <- n
					_, err = w.Write(make([]byte, 1024))
					return err
				}
				jobRequest(t, s.tel, 4, "background", ctx, resume)
				waitJob(t, s.tel, 4, "ready")
				if n := <-offsets; n != 1024 {
					t.Fatal(n)
				}
			} else if n, total, ready := s.tel.store().attachmentProgress(attachmentPeer, 4); n != 0 || total != 0 || ready {
				t.Fatal(n, total, ready)
			}
		})
	}
}

func newTelTestServerWithAttachmentDir(old *Server) *Server {
	s := &Server{dataDir: old.dataDir}
	s.tel = newTelHub(s, s.dataDir)
	return s
}

func TestAttachmentJobsBoundConcurrency(t *testing.T) {
	s := newTelTestServer(t)
	defer s.Shutdown()
	started := make(chan int, 4)
	download := func(ctx context.Context, _ tgbridge.Peer, id int, _ func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
		started <- id
		<-ctx.Done()
		return ctx.Err()
	}
	for id := 1; id <= 4; id++ {
		jobRequest(t, s.tel, id, "background", context.Background(), download)
	}
	first, second := <-started, <-started
	for id := 1; id <= 4; id++ {
		st := jobRequest(t, s.tel, id, "statusOnly", context.Background(), nil)
		want := "queued"
		if id == first || id == second {
			want = "preparing"
		}
		if st.Stage != want {
			t.Fatal(id, st)
		}
	}
	select {
	case id := <-started:
		t.Fatal("extra worker", id)
	case <-time.After(25 * time.Millisecond):
	}
	jobRequest(t, s.tel, first, "cancel", context.Background(), nil)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("queue did not advance")
	}
}

func TestAttachmentRetryBackoff(t *testing.T) {
	var b attachmentBackoff
	for i := range 1000 {
		got := b.next(tgbridge.ErrNotConnected, false)
		if got <= 0 || got > time.Minute || i > 6 && got != time.Minute {
			t.Fatalf("outage retry %d: %s", i, got)
		}
	}
	if got := b.next(io.ErrUnexpectedEOF, true); got != time.Second {
		t.Fatalf("progress delay: %s", got)
	}
	if got := b.next(tgerr.New(420, "FLOOD_WAIT_300"), false); got != 5*time.Minute {
		t.Fatalf("flood delay: %s", got)
	}
	if got := b.next(tgerr.New(403, "CHAT_FORBIDDEN"), false); got != 0 {
		t.Fatal(got)
	}
	for i := range 3 {
		got := b.next(errors.New("unexpected failure"), false)
		if (got == 0) != (i == 2) {
			t.Fatalf("unknown failure %d: %s", i, got)
		}
	}
}

func TestCancelWhileAttachmentRPCStillUnwinding(t *testing.T) {
	s := newTelTestServer(t)
	defer s.Shutdown()
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{})
	download := func(ctx context.Context, _ tgbridge.Peer, _ int, _ func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
		close(started)
		select {
		case <-release:
		case <-time.After(3 * time.Second):
		}
		return ctx.Err()
	}
	jobRequest(t, s.tel, 4, "background", t.Context(), download)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("job didn't start")
	}
	now := time.Now()
	for _, action := range []string{"cancel", "statusOnly"} {
		if st := jobRequest(t, s.tel, 4, action, t.Context(), nil); st.State != "paused" {
			t.Fatal(st)
		}
	}
	if time.Since(now) > time.Second {
		t.Fatal("cancel blocked on network")
	}
}

func TestAttachmentStalledRPC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := func(*tgbridge.Attachment) (io.Writer, int64, error) { return io.Discard, 0, nil }
		for _, before := range []bool{true, false} {
			start := time.Now()
			err := attachmentAttempt(t.Context(), attachmentPeer, 4, begin, func(ctx context.Context, _ tgbridge.Peer, _ int, start func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
				if !before {
					w, _, err := start(&tgbridge.Attachment{Size: 323174})
					if err != nil {
						return err
					}
					for range 3 {
						time.Sleep(telCallTimeout / 2)
						if ctx.Err() != nil {
							t.Fatal("active transfer timed out")
						}
						if _, err = w.Write([]byte{1}); err != nil {
							return err
						}
					}
				}
				<-ctx.Done()
				return ctx.Err()
			})
			want := telCallTimeout
			if !before {
				want += 3 * telCallTimeout / 2
			}
			if time.Since(start) != want || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(time.Since(start), err)
			}
		}
	})
}

func TestAttachmentImmediateRestart(t *testing.T) {
	for _, cancelAgain := range []bool{false, true} {
		s := newTelTestServer(t)
		release := make(chan struct{})
		entered := make(chan struct{})
		var calls atomic.Int32
		download := func(ctx context.Context, _ tgbridge.Peer, _ int, begin func(*tgbridge.Attachment) (io.Writer, int64, error)) error {
			n := calls.Add(1)
			w, off, err := begin(&tgbridge.Attachment{Size: 2048, MediaID: 55})
			if err != nil {
				return err
			}
			if off != int64(n-1)*1024 {
				t.Error("wrong resume offset", off)
			}
			if _, err = w.Write(make([]byte, 1024)); err != nil {
				return err
			}
			if n == 1 {
				close(entered)
				select {
				case <-release:
				case <-time.After(4 * time.Second):
				}
				return ctx.Err()
			}
			return nil
		}
		request := func(action string) telAttachmentStatus { return jobRequest(t, s.tel, 4, action, t.Context(), download) }
		request("background")
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("no writer")
		}
		request("cancel")
		for _, action := range []string{"background", "background", "statusOnly"} {
			if st := request(action); st.Stage != "queued" || st.State != "loading" || calls.Load() != 1 {
				t.Fatal(st)
			}
		}
		if cancelAgain {
			request("cancel")
		}
		close(release)
		if !cancelAgain {
			waitJob(t, s.tel, 4, "ready")
		}
		s.Shutdown()
		if calls.Load() != 2 && !cancelAgain || calls.Load() != 1 && cancelAgain {
			t.Fatal(calls.Load())
		}
	}
}

func TestAttachmentMissingRelayStopsAndSavedRelaySurvivesRestart(t *testing.T) {
	s := newTelTestServer(t)
	h := s.tel
	if err := h.connectForTransfer(t.Context()); !errors.Is(err, errAttachmentNeedsRelay) {
		t.Fatal(err)
	}
	var retry attachmentBackoff
	if retry.next(errAttachmentNeedsRelay, false) != 0 {
		t.Fatal("missing relay was retried")
	}
	cfg := Config{Domain: "relay.example.com", ServerKey: "fixture"}
	if err := s.saveProfiles(&ProfileList{TelAuthorized: true, TelLastServer: chatServerKey(cfg.Domain), Profiles: []Profile{{Config: cfg, Nickname: "Fixture"}}}); err != nil {
		t.Fatal(err)
	}
	restored, name := h.attachmentRelay()
	if restored.Domain != cfg.Domain || name != "Fixture" {
		t.Fatal("saved relay unavailable")
	}
}

func TestTransferWaitsForExistingConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &telHub{connecting: true, connGen: 1}
		ready := make(chan error, 2)
		for range 2 {
			go func() { ready <- h.connectForTransfer(t.Context()) }()
		}
		synctest.Wait()
		select {
		case err := <-ready:
			t.Fatalf("transfer returned before connection completed: %v", err)
		default:
		}
		h.mu.Lock()
		h.bridge = tgbridge.NewBridge()
		h.mu.Unlock()
		h.connectDone(1, nil)
		for range 2 {
			if err := <-ready; err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestTransferConnectionWaitEndsOnCancellationFailureOrSwitch(t *testing.T) {
	for _, outcome := range []string{"request canceled", "connect failed", "relay switched"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := &telHub{connecting: true, connGen: 1}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- h.connectForTransfer(ctx) }()
				synctest.Wait()
				want := context.Canceled
				switch outcome {
				case "request canceled":
					cancel()
				case "connect failed":
					want = tgbridge.ErrNotConnected
					h.connectDone(1, want)
				case "relay switched":
					h.disconnect()
					h.mu.Lock()
					h.bridge = tgbridge.NewBridge()
					h.mu.Unlock()
				}
				if err := <-done; !errors.Is(err, want) {
					t.Fatalf("wait returned %v, want %v", err, want)
				}
			})
		})
	}
}
