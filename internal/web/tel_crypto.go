package web

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// Telegram at-rest encryption.
//
// The MTProto session and, later, the message cache are sealed with
// AES-256-GCM under their own data key, reusing the Saved primitives
// (sealBytes / openBytes / deriveKEK). The DEK is wrapped exactly the way
// Saved's is:
//
//   - device mode (default): wrapped under a random key at <dataDir>/tel/devicekey.
//   - passphrase mode: wrapped under an Argon2id key from the user's passcode,
//     with the device-key file removed, so the data is useless without it.
//
// A SEPARATE keyring from Saved on purpose. One passphrase can drive both, but
// resetting or regenerating one store's key must never orphan the other -- and
// session.json is the one file here that cannot be rebuilt: losing it is a
// silent logout.
type telCrypto struct {
	dek    [32]byte
	dir    string
	mode   string // "device" | "passphrase"
	locked bool
}

// telCryptoDir holds the keyring, inside the Telegram data dir.
func telCryptoDir(dir string) string { return filepath.Join(dir, "keys") }

func (tc *telCrypto) keyringPath() string   { return filepath.Join(tc.dir, "keyring.json") }
func (tc *telCrypto) deviceKeyPath() string { return filepath.Join(tc.dir, "devicekey") }

// errTelLocked means the key is unavailable, so sealed bytes must be left
// alone rather than overwritten. Only ever used in passcode mode, where the
// user holds the means to unlock.
var errTelLocked = errors.New("tel: store is locked")

// Keep keyring, device key and remembered DEK consistent across concurrent
// opens and passcode changes. A slow KDF must not block unrelated accounts.
var telKeyLocks sync.Map // cleaned keys directory -> *sync.Mutex

func lockTelKeys(keysDir string) func() {
	v, _ := telKeyLocks.LoadOrStore(filepath.Clean(keysDir), new(sync.Mutex))
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// telUnlocked remembers the data key of a passphrase-mode store that has been
// opened this run, keyed by its keys directory.
//
// loadTelCrypto is deliberately called per use rather than cached, so turning
// a passcode on or off takes effect without a restart -- which means there is
// no live handle to swap an unlocked key into. This is where the key lives
// instead: in memory for the life of the process, never on disk.
var telUnlocked sync.Map // keys dir -> [32]byte

func rememberTelKey(keysDir string, dek [32]byte) { telUnlocked.Store(keysDir, dek) }
func forgetTelKey(keysDir string)                 { telUnlocked.Delete(keysDir) }

func recallTelKey(keysDir string) ([32]byte, bool) {
	v, ok := telUnlocked.Load(keysDir)
	if !ok {
		return [32]byte{}, false
	}
	dek, ok := v.([32]byte)
	return dek, ok
}

// resetSealed deletes data nobody can ever read again.
//
// Locking only helps when SOMEONE can still unlock. In device mode the key is
// a file beside the data and the user has nothing to type: if it is gone, the
// session and cache are unrecoverable by anyone, and keeping them would brick
// the section for ever instead of costing one sign-in. Passcode mode is the
// opposite -- the user does hold the key -- so that path locks instead.
func resetSealed(dir string) {
	for _, p := range []string{
		filepath.Join(dir, "session.json"),
		telCachePath(dir),
	} {
		if err := os.Remove(p); err == nil {
			log.Printf("tel: %s was sealed under a key that is gone — removed so the app can start fresh", filepath.Base(p))
		}
	}
}

// loadTelCrypto loads or initialises the Telegram keyring. A first run makes a
// DEK and device key; a passing read error locks, a keyring that is gone or
// cut short starts fresh.
func loadTelCrypto(dir string) (*telCrypto, error) {
	defer lockTelKeys(telCryptoDir(dir))()
	tc := &telCrypto{dir: telCryptoDir(dir), mode: "device"}
	if err := os.MkdirAll(tc.dir, 0o700); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(tc.keyringPath())
	if err != nil {
		if !os.IsNotExist(err) {
			// Present but unreadable: a transient I/O or permission problem,
			// where the bytes may well come back on the next read. This one
			// DOES lock -- re-initialising on a passing error would throw away
			// a session that was never really lost.
			log.Printf("tel: keyring unreadable (%v) — leaving the session alone for now", err)
			tc.locked = true
			return tc, nil
		}
		// No keyring at all, so anything already here is sealed under a key
		// that no longer exists. Nothing can decrypt it, now or later.
		resetSealed(dir)
		return tc, tc.initDevice()
	}

	var kr savedKeyring
	if err := json.Unmarshal(raw, &kr); err != nil {
		// The bytes are there and will not change: the wrapped key is lost
		// exactly as if the file were missing.
		log.Printf("tel: keyring damaged — starting fresh")
		resetSealed(dir)
		return tc, tc.initDevice()
	}
	tc.mode = kr.Mode
	if kr.Mode == "passphrase" {
		// Unlocked earlier in this run? Then the key is in memory and the
		// store is usable; otherwise it stays locked until the user types it,
		// and seal/open refuse rather than clobbering what is on disk.
		if dek, ok := recallTelKey(tc.dir); ok {
			tc.dek = dek
			return tc, nil
		}
		tc.locked = true
		return tc, nil
	}
	dk, err := os.ReadFile(tc.deviceKeyPath())
	if err != nil && !os.IsNotExist(err) {
		// A transient read failure must not discard a recoverable session.
		tc.locked = true
		return tc, nil
	}
	if err != nil || len(dk) != 32 {
		// Device mode with no device key. Unrecoverable: start over rather
		// than leave the user with a section that can never open again.
		log.Printf("tel: device key missing — starting fresh")
		resetSealed(dir)
		return tc, tc.initDevice()
	}
	var kek [32]byte
	copy(kek[:], dk)
	dek, err := openBytes(kek, kr.WrappedDEK)
	if err != nil {
		log.Printf("tel: device key does not open the keyring — starting fresh")
		resetSealed(dir)
		return tc, tc.initDevice()
	}
	copy(tc.dek[:], dek)
	return tc, nil
}

func (tc *telCrypto) initDevice() error {
	if _, err := rand.Read(tc.dek[:]); err != nil {
		return err
	}
	var kek [32]byte
	if _, err := rand.Read(kek[:]); err != nil {
		return err
	}
	if err := writeKeyFile(tc.deviceKeyPath(), kek[:]); err != nil {
		return err
	}
	tc.mode = "device"
	tc.locked = false
	return tc.writeKeyring(savedKeyring{Mode: "device", WrappedDEK: sealBytes(kek, tc.dek[:])})
}

func (tc *telCrypto) writeKeyring(kr savedKeyring) error {
	data, err := json.MarshalIndent(kr, "", "  ")
	if err != nil {
		return err
	}
	return writeKeyFile(tc.keyringPath(), data)
}

// setPassphrase rewraps the SAME DEK under a passcode-derived key and removes
// the device key. The DEK is never regenerated, so the sealed session survives.
func (tc *telCrypto) setPassphrase(passphrase string) error {
	defer lockTelKeys(tc.dir)()
	if tc.locked {
		return errTelLocked
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	kek := deriveKEK(passphrase, salt)
	if err := tc.writeKeyring(savedKeyring{
		Mode: "passphrase", WrappedDEK: sealBytes(kek, tc.dek[:]), Salt: salt,
	}); err != nil {
		return err
	}
	// Only after the keyring is safely on disk: until then the device key is
	// the only way back to the data.
	_ = os.Remove(tc.deviceKeyPath())
	tc.mode = "passphrase"
	// The user just proved they hold it, so this run stays unlocked -- without
	// this, setting a passcode would lock the section until the next restart.
	rememberTelKey(tc.dir, tc.dek)
	return nil
}

// unlockTelCrypto opens a passphrase-mode keyring for this run.
func unlockTelCrypto(dir, passphrase string) (*telCrypto, error) {
	defer lockTelKeys(telCryptoDir(dir))()
	tc := &telCrypto{dir: telCryptoDir(dir), mode: "passphrase", locked: true}
	raw, err := os.ReadFile(tc.keyringPath())
	if err != nil {
		return nil, err
	}
	var kr savedKeyring
	if err := json.Unmarshal(raw, &kr); err != nil {
		return nil, err
	}
	if kr.Mode != "passphrase" {
		return nil, errors.New("tel: no passphrase set")
	}
	dek, err := openBytes(deriveKEK(passphrase, kr.Salt), kr.WrappedDEK)
	if err != nil {
		return nil, errBadPassphrase
	}
	copy(tc.dek[:], dek)
	tc.locked = false
	rememberTelKey(tc.dir, tc.dek)
	return tc, nil
}

// removePassphrase goes back to device mode, keeping the same DEK.
func (tc *telCrypto) removePassphrase() error {
	defer lockTelKeys(tc.dir)()
	if tc.locked {
		return errTelLocked
	}
	// Another handle may already have removed the passcode. Replacing a
	// live device key before writing its keyring would risk losing the session.
	raw, err := os.ReadFile(tc.keyringPath())
	if err != nil {
		return err
	}
	var kr savedKeyring
	if err := json.Unmarshal(raw, &kr); err != nil {
		return err
	}
	if kr.Mode == "device" {
		tc.mode = "device"
		return nil
	}
	var kek [32]byte
	if _, err := rand.Read(kek[:]); err != nil {
		return err
	}
	if err := writeKeyFile(tc.deviceKeyPath(), kek[:]); err != nil {
		return err
	}
	if err := tc.writeKeyring(savedKeyring{Mode: "device", WrappedDEK: sealBytes(kek, tc.dek[:])}); err != nil {
		return err
	}
	tc.mode = "device"
	// The device key is back on disk, so nothing needs the in-memory copy.
	forgetTelKey(tc.dir)
	return nil
}

// seal/open are what the session file and the cache use. A locked store seals
// nothing, so callers must check: writing plaintext over sealed bytes would
// undo the encryption, and writing under a wrong key would orphan them.
func (tc *telCrypto) seal(plain []byte) ([]byte, error) {
	if tc == nil || tc.locked {
		return nil, errTelLocked
	}
	return sealBytes(tc.dek, plain), nil
}

func (tc *telCrypto) open(sealed []byte) ([]byte, error) {
	if tc == nil || tc.locked {
		return nil, errTelLocked
	}
	return openBytes(tc.dek, sealed)
}
