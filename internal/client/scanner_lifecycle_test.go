package client

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sartoopjj/thefeed/internal/protocol"
)

func offlineScanConfig() ScannerConfig {
	return ScannerConfig{Domain: "test.invalid", Passphrase: "fixture", Targets: []string{"192.0.2.1"}, RateLimit: 2, ExpandSubnet: true}
}

func waitForScanEnd(t *testing.T, rs *ResolverScanner) ScannerProgress {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		p := rs.Progress()
		if p.Scanned > p.Total || p.Found > p.Scanned {
			t.Fatalf("inconsistent progress: %+v", p)
		}
		if p.State == ScannerDone {
			return p
		}
		time.Sleep(time.Millisecond)
	}
	rs.Stop()
	t.Fatal("scanner did not finish")
	return ScannerProgress{}
}

func TestScannerBatchCompletion(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		targets              []string
		expand, healthy      bool
		limit, workers, want int
	}{
		{"disabled", nil, false, true, 0, 1, 1},
		{"none", nil, true, false, 0, 2, 1},
		{"single", nil, true, true, 0, 1, 254},
		{"overlap", []string{"192.0.2.1", "192.0.2.2", "192.0.2.1:53"}, true, true, 0, 8, 254},
		{"two groups", []string{"192.0.2.1", "198.51.100.1"}, true, true, 0, 16, 508},
		{"all present", []string{"192.0.2.0/24"}, true, true, 0, 3, 254},
		{"IPv6", []string{"2001:db8::1"}, true, true, 0, 2, 1},
		{"capped", nil, true, true, 5, 8, 5},
		{"no remaining budget", nil, true, true, 1, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := offlineScanConfig()
			if tc.targets != nil {
				cfg.Targets = tc.targets
			}
			cfg.MaxIPs, cfg.RateLimit, cfg.ExpandSubnet = tc.limit, tc.workers, tc.expand
			rs := NewResolverScanner()
			var seen sync.Map
			rs.probe = func(_ context.Context, ip string) (time.Duration, bool) {
				if _, dup := seen.LoadOrStore(ip, true); dup {
					t.Errorf("duplicate %s", ip)
				}
				return time.Duration(len(ip)) * time.Millisecond, tc.healthy
			}
			if err := rs.Start(cfg); err != nil {
				t.Fatal(err)
			}
			p := waitForScanEnd(t, rs)
			if p.Total != tc.want || p.Scanned != tc.want || tc.healthy && p.Found != tc.want || !tc.healthy && p.Found != 0 {
				t.Fatalf("total=%d scanned=%d found=%d", p.Total, p.Scanned, p.Found)
			}
			for i := 1; i < len(p.Results); i++ {
				if p.Results[i].LatencyMs < p.Results[i-1].LatencyMs {
					t.Fatal("not sorted")
				}
			}
		})
	}
}

func TestScannerPauseDuringExpansion(t *testing.T) {
	rs := NewResolverScanner()
	cfg := offlineScanConfig()
	cfg.RateLimit = 1
	cfg.MaxIPs = 6
	var calls atomic.Int32
	entered := make(chan struct{})
	rs.probe = func(ctx context.Context, _ string) (time.Duration, bool) {
		if calls.Add(1) == 2 {
			close(entered)
			<-ctx.Done()
			return 0, false
		}
		return time.Millisecond, true
	}
	if err := rs.Start(cfg); err != nil {
		t.Fatal(err)
	}
	defer rs.Stop()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no second batch")
	}
	rs.Pause()
	rs.Pause()
	if p := rs.Progress(); p.State != ScannerPaused || p.Scanned != 1 || p.Found != 1 {
		t.Fatal(p)
	}
	if err := rs.Start(cfg); err == nil {
		t.Fatal("allowed overlapping start")
	}
	rs.Resume()
	rs.Resume()
	if p := waitForScanEnd(t, rs); p.Scanned != 6 || p.Found != 6 || calls.Load() != 7 {
		t.Fatal(p)
	}
}

func TestScannerStopRestartIsolation(t *testing.T) {
	rs := NewResolverScanner()
	cfg := offlineScanConfig()
	entered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	rs.probe = func(context.Context, string) (time.Duration, bool) {
		close(entered)
		<-release
		close(returned)
		return 0, true
	}
	if err := rs.Start(cfg); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no probe")
	}
	rs.Pause()
	rs.Stop()
	rs.Stop()
	rs.probe = func(context.Context, string) (time.Duration, bool) { return 0, false }
	if err := rs.Start(cfg); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-returned
	if p := waitForScanEnd(t, rs); p.Total != 1 || p.Scanned != 1 || p.Found != 0 {
		t.Fatal(p)
	}
}

func TestScannerCancelBlockedRead(t *testing.T) {
	sock, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var key [protocol.KeySize]byte
		NewResolverScanner().probeResolver(ctx, sock.LocalAddr().String(), key, key, "test.invalid", protocol.QuerySingleLabel, 10*time.Second)
	}()
	_ = sock.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err = sock.ReadFrom(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked until network timeout")
	}
}

func TestScannerPauseBeforeLastReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rs := NewResolverScanner()
		cfg := offlineScanConfig()
		cfg.ExpandSubnet = false
		entered, release := make(chan struct{}), make(chan struct{})
		rs.probe = func(context.Context, string) (time.Duration, bool) {
			close(entered)
			<-release
			return time.Millisecond, true
		}
		if err := rs.Start(cfg); err != nil {
			t.Fatal(err)
		}
		defer rs.Stop()
		<-entered
		rs.Pause()
		close(release)
		synctest.Wait()
		if p := rs.Progress(); p.State != ScannerPaused || p.Scanned != 0 || p.Found != 0 {
			t.Fatalf("paused snapshot changed: %+v", p)
		}
		rs.Resume()
		synctest.Wait()
		if p := rs.Progress(); p.State != ScannerDone || p.Scanned != 1 || p.Found != 1 {
			t.Fatal(p)
		}
	})
}

func TestScannerRejectsExcessiveWork(t *testing.T) {
	rs := NewResolverScanner()
	cfg := offlineScanConfig()
	cfg.RateLimit = 501
	if err := rs.Start(cfg); err == nil {
		rs.Stop()
		t.Fatal("excessive concurrency accepted")
	}
	if _, err := expandCIDR("2001:db8::/111"); err == nil {
		t.Fatal("oversized IPv6 range accepted")
	}
	if ips, err := expandCIDR("2001:db8::/126"); err != nil || len(ips) != 4 {
		t.Fatal(ips, err)
	}
}
