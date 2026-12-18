package web

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestTelKeyringConcurrentFirstOpen(t *testing.T) {
	dir := t.TempDir()
	const readers = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	handles := make([]*telCrypto, readers)
	for i := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tc, err := loadTelCrypto(dir)
			if err != nil || tc.locked {
				t.Error("initialization failed")
				return
			}
			handles[i] = tc
		}()
	}
	close(start)
	wg.Wait()
	reopened, err := loadTelCrypto(dir)
	if err != nil || reopened.locked {
		t.Fatal("reopen failed")
	}
	for _, tc := range handles {
		if tc == nil || tc.dek != reopened.dek {
			t.Fatal("concurrent handles disagree with persisted key")
		}
	}
}

func TestTelKeyringDuringPasscodeChanges(t *testing.T) {
	dir := t.TempDir()
	tc, err := loadTelCrypto(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer forgetTelKey(tc.dir)
	original := tc.dek
	sealed, err := tc.seal([]byte("sample"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "session.json"), telCachePath(dir)} {
		if err := os.WriteFile(path, sealed, 0600); err != nil {
			t.Fatal(err)
		}
	}
	other, err := loadTelCrypto(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func() error{func() error { return tc.setPassphrase("sample") }, tc.removePassphrase} {
		done := make(chan error, 1)
		go func() { done <- change() }()
		for range 24 {
			opened, e := loadTelCrypto(dir)
			if e != nil || opened.locked || opened.dek != original {
				t.Error("session key unavailable during transition")
				break
			}
		}
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	}
	before, err := os.ReadFile(tc.deviceKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := other.removePassphrase(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(tc.deviceKeyPath())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("duplicate removal rotated the device key")
	}
	reopened, err := loadTelCrypto(dir)
	if err != nil || reopened.dek != original {
		t.Fatal("key changed")
	}
	for _, path := range []string{filepath.Join(dir, "session.json"), telCachePath(dir)} {
		b, e := os.ReadFile(path)
		if e != nil || !bytes.Equal(b, sealed) {
			t.Fatal("session or cache changed")
		}
	}
}

func TestTelKeyringUnreadableDeviceKey(t *testing.T) {
	dir := t.TempDir()
	tc, err := loadTelCrypto(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := tc.deviceKeyPath()
	if err = os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	locked, err := loadTelCrypto(dir)
	if err != nil || !locked.locked {
		t.Fatal("read failure should lock the store")
	}
	if err = os.Rename(path, path+".unreadable"); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path+".bak", path); err != nil {
		t.Fatal(err)
	}
	reopened, err := loadTelCrypto(dir)
	if err != nil || reopened.dek != tc.dek {
		t.Fatal("key lost after transient error")
	}
}
