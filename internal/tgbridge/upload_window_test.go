package tgbridge

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

func TestUploadOverlapsPartAcknowledgements(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	first, third := make(chan struct{}), make(chan struct{})
	var active atomic.Int32
	save := func(ctx context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
		n := active.Add(1)
		defer active.Add(-1)
		if n > 2 {
			return false, errors.New("more than two active parts")
		}
		switch req.FilePart {
		case 0:
			close(first)
			// The third part must start while the first ACK is still pending.
			select {
			case <-third:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		case 1:
			select {
			case <-first:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		case 2:
			close(third)
		}
		return true, nil
	}
	var progress []int64
	file, err := uploadFileParts(ctx, save, "file.bin", make([]byte, 16*1024), func(n int64) error {
		progress = append(progress, n)
		return nil
	})
	want := make([]int64, 5)
	for i := range want {
		want[i] = int64(i) * 4096
	}
	if err != nil || file.Parts != 4 || !slices.Equal(progress, want) {
		t.Fatalf("file %v, progress %v, error %v", file, progress, err)
	}
}

func TestUploadProgressAcrossPartBoundaries(t *testing.T) {
	for _, size := range []int{1, 1024, 4095, 4096, 4097, 1 << 20} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			var progress []int64
			save := func(_ context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
				want := min(4096, size-req.FilePart*4096)
				if len(req.Bytes) != want || want < 1 {
					t.Errorf("part %d has %d bytes, want %d", req.FilePart, len(req.Bytes), want)
				}
				return true, nil
			}
			file, err := uploadFileParts(t.Context(), save, "file.bin", make([]byte, size), func(n int64) error {
				progress = append(progress, n)
				return nil
			})
			parts := (size + 4095) / 4096
			if err != nil || file.Parts != parts || len(progress) != parts+1 ||
				progress[0] != 0 || progress[parts] != int64(size) {
				t.Fatalf("file %v, received %d progress events, error %v", file, len(progress), err)
			}
			remainder := size % 4096
			for i := 1; i < len(progress); i++ {
				delta := progress[i] - progress[i-1]
				if delta == 4096 {
					continue
				}
				if delta <= 0 || delta != int64(remainder) {
					t.Fatalf("unexpected progress increment %d at event %d", delta, i)
				}
				remainder = 0
			}
		})
	}
}

func TestUploadProgressCountsRetriedPartOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var progress []int64
		var calls int
		var fileID int64
		save := func(_ context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
			calls++
			if calls == 1 {
				fileID = req.FileID
				return false, tgerr.New(420, "FLOOD_WAIT_1")
			}
			if req.FileID != fileID || req.FilePart != 0 || len(req.Bytes) != 1024 {
				t.Errorf("retry changed the part")
			}
			return true, nil
		}
		_, err := uploadFileParts(t.Context(), save, "file.bin", make([]byte, 1024), func(n int64) error {
			progress = append(progress, n)
			return nil
		})
		if err != nil || calls != 2 || !slices.Equal(progress, []int64{0, 1024}) {
			t.Fatalf("calls %d, progress %v, error %v", calls, progress, err)
		}
	})
}

func TestUploadFailedPartCancelsPipeline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	second := make(chan struct{})
	refused := errors.New("refused")
	var started atomic.Int32
	var progress []int64
	save := func(ctx context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
		started.Add(1)
		if req.FilePart == 0 {
			select {
			case <-second:
				return false, refused
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		if req.FilePart == 1 {
			close(second)
		}
		<-ctx.Done()
		return false, ctx.Err()
	}
	file, err := uploadFileParts(ctx, save, "file.bin", make([]byte, 4*uploadPartSize), func(n int64) error {
		progress = append(progress, n)
		return nil
	})
	if file != nil || !errors.Is(err, refused) || started.Load() != 2 || !slices.Equal(progress, []int64{0}) {
		t.Fatalf("file %v, started %d parts, progress %v, error %v", file, started.Load(), progress, err)
	}
}

func TestUploadWireProgressBeforeTelegramAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var relayed, confirmed []int64
		// The timer callback can run independently of the simulated RPC.
		// Sleeping advances virtual time but does not synchronize slice access.
		var mu sync.Mutex
		snapshot := func() []int64 {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(relayed)
		}
		ctx := WithUploadWireProgress(t.Context(), func(n int64) {
			mu.Lock()
			defer mu.Unlock()
			relayed = append(relayed, n)
			if len(confirmed) != 1 {
				t.Error("relay estimate arrived after the Telegram acknowledgement")
			}
		})
		save := func(ctx context.Context, req *tg.UploadSaveFilePartRequest) (bool, error) {
			ack := ctx.Value(uploadPartProgressKey{}).(func(int, int))
			ack(16, 4096)
			ack(32, 4096)
			ack(64, 4096)
			time.Sleep(299 * time.Millisecond)
			if relayed := snapshot(); !slices.Equal(relayed, []int64{16}) {
				t.Errorf("burst of ACKs was not coalesced: %v", relayed)
			}
			time.Sleep(2 * time.Millisecond)
			synctest.Wait()
			if relayed := snapshot(); !slices.Equal(relayed, []int64{16, 64}) {
				t.Errorf("latest estimate was not published after the burst: %v", relayed)
			}
			ack(4096, 4096)
			time.Sleep(300 * time.Millisecond)
			synctest.Wait()
			ack(128, 4096)
			return true, nil
		}
		file, err := uploadFileParts(ctx, save, "test.bin", make([]byte, 4096), func(n int64) error {
			confirmed = append(confirmed, n)
			return nil
		})
		if err != nil || file.Parts != 1 || !slices.Equal(relayed, []int64{16, 64, 4095}) ||
			!slices.Equal(confirmed, []int64{0, 4096}) {
			t.Fatalf("wire progress %v, Telegram acknowledgements %v, error %v", relayed, confirmed, err)
		}
	})
}

func TestUploadWireProgressStopsAtCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var relayed []int64
		ctx := WithUploadWireProgress(t.Context(), func(n int64) { relayed = append(relayed, n) })
		save := func(ctx context.Context, _ *tg.UploadSaveFilePartRequest) (bool, error) {
			ack := ctx.Value(uploadPartProgressKey{}).(func(int, int))
			ack(16, 4096)
			ack(4096, 4096)
			return true, nil
		}
		_, err := uploadFileParts(ctx, save, "test.bin", make([]byte, 4096), func(int64) error { return nil })
		time.Sleep(time.Second)
		synctest.Wait()
		if err != nil || !slices.Equal(relayed, []int64{16}) {
			t.Fatalf("late relay updates: %v, error %v", relayed, err)
		}
	})
}
