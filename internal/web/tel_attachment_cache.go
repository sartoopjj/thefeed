package web

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

// The encrypted conversation index authenticates the ciphertext digest, metadata,
// and a fresh random key for each blob. No file is visible through the API
// until its complete digest is in that index.
type telAttachmentEntry struct {
	PeerKey      string
	ChannelID    int64 // zero for account-wide box deletions
	MsgID        int
	SlideID      int64  `json:",omitempty"`
	PhotoQuality string `json:",omitempty"`
	Info         tgbridge.Attachment
	File         string
	Key          [32]byte
	Digest       []byte
	Framed       bool `json:",omitempty"`
	received     int64
	measured     bool
	invalid      bool
	revoked      bool // cursor gap; keep reservation until its writer closes
	onRevoke     context.CancelFunc
}

type telAttachmentVariant struct {
	quality string
	slide   int64
}

func (e *telAttachmentEntry) variant() telAttachmentVariant {
	return telAttachmentVariant{quality: e.PhotoQuality, slide: e.SlideID}
}

func attachmentDir(cachePath string) string {
	return filepath.Join(filepath.Dir(cachePath), "attachments")
}

// A forum, supergroup and broadcast channel share Telegram's channel id
// namespace. Basic groups and users can have the same numeric id.
func attachmentNamespace(key string, channelID int64) string {
	kind, id := telThreadKind(key)
	if channelID != 0 {
		kind = "channel"
	} else if kind == "bot" {
		kind = "user"
	}
	return fmt.Sprintf("%s:%d", kind, id)
}

func (e *telAttachmentEntry) indexKey() string {
	key := fmt.Sprintf("%s/%d", attachmentNamespace(e.PeerKey, e.ChannelID), e.MsgID)
	if e.SlideID != 0 {
		key += fmt.Sprintf("/slide/%d", e.SlideID)
	}
	if e.PhotoQuality != "" {
		key += "/" + e.PhotoQuality
	}
	return key
}

// Without a group entity we cannot distinguish a basic group from a supergroup.
func (c *telCache) attachmentNamespacesLocked(key string) []string {
	kind, id := telThreadKind(key)
	switch tgbridge.PeerKind(kind) {
	case tgbridge.PeerChannel, tgbridge.PeerForum:
		return []string{attachmentNamespace(key, id)}
	case tgbridge.PeerGroup:
		if p, known := c.peerLocked(key); known {
			if p.ChannelBased() {
				return []string{attachmentNamespace(key, id)}
			}
		} else {
			return []string{attachmentNamespace(key, 0), attachmentNamespace(key, id)}
		}
	}
	return []string{attachmentNamespace(key, 0)}
}

func (e *telAttachmentEntry) matches(m tgbridge.Message) bool {
	if e.SlideID != 0 {
		slide := slices.IndexFunc(m.Slides, func(s tgbridge.PhotoSlide) bool { return s.MediaID == e.SlideID })
		if slide < 0 {
			return false
		}
		p := m.Slides[slide]
		m.Media, m.MediaID, m.MediaSize, m.PhotoQualities = tgbridge.MediaPhoto, p.MediaID, p.MediaSize, p.PhotoQualities
	}
	if m.Protected || m.Timed || m.Expires != 0 || m.Media == "" {
		return false
	}
	if e.PhotoQuality != "" {
		if m.Media != tgbridge.MediaPhoto {
			return false
		}
		if len(m.PhotoQualities) > 0 && !slices.ContainsFunc(m.PhotoQualities, func(q tgbridge.PhotoQuality) bool {
			return q.ID == e.PhotoQuality && q.Size == e.Info.Size
		}) {
			return false
		}
	} else if m.MediaSize > 0 && m.MediaSize != e.Info.Size {
		return false
	}
	return m.EditDate == e.Info.EditDate && (m.MediaID == 0 || m.MediaID == e.Info.MediaID)
}

// A cache created before sticker IDs were backfilled can already contain
// the authenticated attachment and a legacy row. Ambiguous peer namespaces
// cannot supply an identity.
func (c *telCache) legacyStickerIDLocked(key string, m tgbridge.Message) int64 {
	if len(c.data.Attachments) == 0 && len(c.data.Partials) == 0 {
		return 0
	}
	var id int64
	for _, ns := range c.attachmentNamespacesLocked(key) {
		k := fmt.Sprintf("%s/%d", ns, m.ID)
		for _, index := range []map[string]telAttachmentEntry{c.data.Attachments, c.data.Partials} {
			e, ok := index[k]
			if !ok || e.Info.MediaID == 0 || e.PeerKey != key || !e.matches(m) {
				continue
			}
			if id != 0 && id != e.Info.MediaID {
				return 0
			}
			id = e.Info.MediaID
		}
	}
	return id
}

func (c *telCache) cleanAttachmentFiles() {
	dir := attachmentDir(c.path)
	entries, _ := os.ReadDir(dir)
	keep := map[string]bool{}
	for _, e := range c.data.Attachments {
		keep[e.File] = true
	}
	for _, e := range c.data.Partials {
		keep[e.File] = true
	}
	for _, f := range entries {
		if !keep[f.Name()] && !f.IsDir() {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}

func (c *telCache) invalidateAttachmentsLocked(match func(*telAttachmentEntry) bool) bool {
	changed := false
	for k, e := range c.data.Attachments {
		if match(&e) {
			delete(c.data.Attachments, k)
			_ = os.Remove(filepath.Join(attachmentDir(c.path), e.File))
			changed = true
		}
	}
	for k, e := range c.data.Partials {
		if match(&e) {
			c.removePartialLocked(k)
			changed = true
		}
	}
	for k, e := range c.pendingAttachments {
		if match(e) {
			c.revokeAttachmentLocked(k)
		}
	}
	return changed
}

func (c *telCache) checkAttachmentPeerLocked(p tgbridge.Peer) bool {
	if p.Protected {
		key := telCacheKey(p)
		namespace := attachmentNamespace(key, 0)
		if p.ChannelBased() {
			namespace = attachmentNamespace(key, p.ID)
		}
		return c.invalidateAttachmentsLocked(func(e *telAttachmentEntry) bool { return attachmentNamespace(e.PeerKey, e.ChannelID) == namespace })
	}
	return false
}

// A slideshow can be older than the retained message window. Invalidate by
// the actual attachment keys, even when the previous slide list was evicted.
func (c *telCache) checkSlidesLocked(key string, rows map[int]tgbridge.Message) {
	if len(c.data.Attachments)+len(c.data.Partials)+len(c.pendingAttachments) == 0 {
		return
	}
	namespaces := c.attachmentNamespacesLocked(key)
	c.invalidateAttachmentsLocked(func(e *telAttachmentEntry) bool {
		if e.SlideID == 0 {
			return false
		}
		m, ok := rows[e.MsgID]
		if !ok || !slices.Contains(namespaces, attachmentNamespace(e.PeerKey, e.ChannelID)) {
			return false
		}
		if e.Info.MediaID == 0 { // reserved, before the bridge supplied metadata
			return m.Protected || m.Timed || m.Expires != 0 ||
				!slices.ContainsFunc(m.Slides, func(s tgbridge.PhotoSlide) bool { return s.MediaID == e.SlideID })
		}
		return !e.matches(m)
	})
}

func (c *telCache) checkAttachmentMessageLocked(key string, m tgbridge.Message) {
	if len(c.data.Attachments) == 0 && len(c.pendingAttachments) == 0 && len(c.data.Partials) == 0 {
		return
	}
	for _, namespace := range c.attachmentNamespacesLocked(key) {
		key := fmt.Sprintf("%s/%d", namespace, m.ID)
		c.checkAttachmentEntryLocked(key, m)
		for _, quality := range tgbridge.PhotoQualityIDs {
			c.checkAttachmentEntryLocked(key+"/"+string(quality), m)
		}
	}
}

func (c *telCache) checkAttachmentEntryLocked(k string, m tgbridge.Message) {
	if entry, ok := c.data.Attachments[k]; ok && (m.MediaID == 0 || !entry.matches(m)) {
		delete(c.data.Attachments, k)
		_ = os.Remove(filepath.Join(attachmentDir(c.path), entry.File))
	}
	if part, ok := c.data.Partials[k]; ok && (m.MediaID == 0 || !part.matches(m)) {
		c.removePartialLocked(k)
	}
	if e := c.pendingAttachments[k]; e != nil && (m.MediaID == 0 || m.Protected || m.Timed || m.Expires != 0 || m.Media == "" || (e.Info.MediaID != 0 && !e.matches(m))) {
		c.revokeAttachmentLocked(k)
	}
}

// A cursor gap can hide arbitrary deletions and edits. The next download
// must obtain a fresh message before these bytes are eligible for reuse.
func (c *telCache) invalidateForResync() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Stop active writers before a new request can open the same file.
	// Keep the authenticated partial: resumeAttachment always revalidates
	// Telegram's current permissions and media identity before appending.
	for _, e := range c.pendingAttachments {
		e.revoked = true
		if e.onRevoke != nil {
			e.onRevoke()
		}
	}
	if len(c.data.Attachments) > 0 {
		for k, e := range c.data.Attachments {
			delete(c.data.Attachments, k)
			if e.Framed && c.data.Partials[k].File == "" {
				// A fresh Telegram lookup can revalidate the whole file without
				// requesting any media bytes. It is invisible to cachedOnly
				// until the writer authenticates the records and publishes again.
				if c.data.Partials == nil {
					c.data.Partials = make(map[string]telAttachmentEntry)
				}
				e.received, e.measured = e.Info.Size, true
				c.data.Partials[k] = e
			} else {
				_ = os.Remove(filepath.Join(attachmentDir(c.path), e.File))
			}
		}
		c.saveLocked()
	}
}

// Each blob has its own one-use key, so CTR can start at zero. Verify the
// ciphertext against the sealed digest before releasing any plaintext.
func (e *telAttachmentEntry) stream() cipher.Stream {
	block, err := aes.NewCipher(e.Key[:])
	if err != nil {
		panic(err)
	}
	return cipher.NewCTR(block, make([]byte, aes.BlockSize))
}

type telAttachmentReader struct {
	*os.File
	info   tgbridge.Attachment
	reader io.Reader
	digest []byte
}

func (e *telAttachmentEntry) open(dir string) *telAttachmentReader {
	if !filepath.IsLocal(e.File) || filepath.Base(e.File) != e.File {
		return nil
	}
	f, err := os.Open(filepath.Join(dir, e.File))
	if err != nil {
		return nil
	}
	sum := sha256.New()
	n, err := io.Copy(sum, f)
	if err != nil || (!e.Framed && n != e.Info.Size) || !bytes.Equal(sum.Sum(nil), e.Digest) {
		f.Close()
		return nil
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil
	}
	var reader io.Reader
	if e.Framed {
		reader = newAttachmentFrames(f, e, nil)
	} else {
		reader = &cipher.StreamReader{S: e.stream(), R: f}
	}
	return &telAttachmentReader{File: f, info: e.Info, reader: reader, digest: e.Digest}
}

var errAttachmentPending = errors.New("attachment download in progress")

// reusableStickerLocked requires a known, unrestricted message in this account.
func (c *telCache) reusableStickerLocked(e *telAttachmentEntry) (tgbridge.Message, bool) {
	peer, _ := c.peerLocked(e.PeerKey)
	thread := c.data.Threads[e.PeerKey]
	deleted := c.data.BoxDeleted
	if e.ChannelID != 0 {
		deleted = thread.Deleted
	}
	if peer.Protected || slices.Contains(deleted, e.MsgID) {
		return tgbridge.Message{}, false
	}
	for _, m := range thread.Msgs {
		if m.ID == e.MsgID && m.Media == tgbridge.MediaSticker && m.MediaID != 0 &&
			!m.Protected && !m.Timed && m.Expires == 0 {
			return m, true
		}
	}
	return tgbridge.Message{}, false
}

// Reuse the original encrypted blob without adding a second index entry.
// Deletion, cache limits and sign-out can still remove it in the usual way.
func (c *telCache) openSharedStickerLocked(e *telAttachmentEntry) *telAttachmentReader {
	if e.PhotoQuality != "" || e.SlideID != 0 {
		return nil
	}
	target, ok := c.reusableStickerLocked(e)
	if !ok {
		return nil
	}
	for key, source := range c.data.Attachments {
		if source.invalid || source.Info.MediaID != target.MediaID ||
			(target.MediaSize > 0 && target.MediaSize != source.Info.Size) {
			continue
		}
		msg, ok := c.reusableStickerLocked(&source)
		if !ok || !source.matches(msg) {
			continue
		}
		c.mu.Unlock()
		reader := source.open(attachmentDir(c.path))
		c.mu.Lock()
		now := c.data.Attachments[key]
		current, allowed := c.reusableStickerLocked(e)
		sourceMsg, sourceAllowed := c.reusableStickerLocked(&now)
		if reader != nil {
			if now.File == source.File && !now.invalid && allowed && current.MediaID == target.MediaID &&
				current.MediaSize == target.MediaSize && sourceAllowed && now.matches(sourceMsg) {
				return reader
			}
			reader.Close()
		} else if now.File == source.File {
			now.invalid = true
			c.data.Attachments[key] = now
		}
		// The index may have changed while unlocked. Do not resume its iterator.
		return nil
	}
	return nil
}

func newTelAttachmentEntry(p tgbridge.Peer, id int, variants []telAttachmentVariant) *telAttachmentEntry {
	e := &telAttachmentEntry{PeerKey: telCacheKey(p), MsgID: id}
	if p.ChannelBased() {
		e.ChannelID = p.ID
	}
	if len(variants) > 0 {
		e.PhotoQuality, e.SlideID = variants[0].quality, variants[0].slide
	}
	return e
}

func (c *telCache) attachmentRequest(p tgbridge.Peer, id int, local bool, variants ...telAttachmentVariant) (*telAttachmentEntry, *telAttachmentReader, error) {
	e := newTelAttachmentEntry(p, id, variants)
	c.mu.Lock()
	defer c.mu.Unlock()
	k := e.indexKey()
	for {
		peer, _ := c.peerLocked(e.PeerKey)
		deleted := c.data.BoxDeleted
		if e.ChannelID != 0 {
			deleted = c.data.Threads[e.PeerKey].Deleted
		}
		if p.Protected || peer.Protected || slices.Contains(deleted, id) {
			return nil, nil, tgbridge.ErrAttachmentUnavailable
		}
		entry, hit := c.data.Attachments[k]
		for _, m := range c.data.Threads[e.PeerKey].Msgs {
			if m.ID != id {
				continue
			}
			if m.Protected || m.Timed || m.Expires != 0 {
				return nil, nil, tgbridge.ErrAttachmentUnavailable
			}
			if e.SlideID != 0 && !slices.ContainsFunc(m.Slides, func(s tgbridge.PhotoSlide) bool { return s.MediaID == e.SlideID }) {
				return nil, nil, tgbridge.ErrAttachmentUnavailable
			}
			hit = hit && entry.matches(m)
			break
		}
		if !hit {
			break
		}
		// Hashing a large blob must not block edits, deletes, or another chat.
		c.mu.Unlock()
		reader := entry.open(attachmentDir(c.path))
		c.mu.Lock()
		if c.data.Attachments[k].File != entry.File {
			if reader != nil {
				reader.Close()
			}
			continue
		}
		if reader != nil {
			return nil, reader, nil
		}
		entry.invalid = true
		c.data.Attachments[k] = entry
		// A transient read error is a miss. Keep the previous file until a
		// replacement has actually downloaded and its index has been saved.
		break
	}
	if reader := c.openSharedStickerLocked(e); reader != nil {
		return nil, reader, nil
	}
	if local || c.tc == nil || c.tc.locked {
		return nil, nil, nil
	}
	if c.pendingAttachments[k] != nil {
		return nil, nil, errAttachmentPending
	}
	if c.pendingAttachments == nil {
		c.pendingAttachments = map[string]*telAttachmentEntry{}
	}
	if part, ok := c.data.Partials[k]; ok {
		e.Info = part.Info
	}
	c.pendingAttachments[k] = e
	return e, nil, nil
}

type attachmentWrite struct {
	cache  *telCache
	entry  *telAttachmentEntry
	aead   cipher.AEAD
	buf    []byte
	f      *os.File
	out    io.Writer
	sum    hash.Hash
	n      int64
	failed bool
}

// A full disk may disable caching while the user's original download continues.
func (w *attachmentWrite) Write(p []byte) (int, error) {
	if w.aead != nil {
		return w.writeFrames(p)
	}
	if !w.failed {
		n, err := w.out.Write(p)
		w.n += int64(n)
		w.failed = err != nil || n != len(p)
	}
	return len(p), nil
}

// A legacy sticker row has its emoji and size but no document ID. Record
// the authoritative identity obtained by this download in the sealed thread
// so later history refreshes can reconcile it with the same representation.
func (c *telCache) setAttachmentInfoLocked(e *telAttachmentEntry, a *tgbridge.Attachment) bool {
	if e.SlideID != 0 && a.MediaID != e.SlideID {
		return false
	}
	e.Info = tgbridge.Attachment{Name: a.Name, MIME: a.MIME, Size: a.Size, MediaID: a.MediaID, EditDate: a.EditDate}
	msgs := c.data.Threads[e.PeerKey].Msgs
	for i := range msgs {
		m := &msgs[i]
		if m.ID != e.MsgID {
			continue
		}
		if !e.matches(*m) {
			return false
		}
		if m.Media == tgbridge.MediaSticker && m.MediaID == 0 && e.SlideID == 0 {
			m.MediaID = a.MediaID
		}
		return true
	}
	// An older page can still be open. The bridge verified the requested
	// photo against its parent message and we checked its identity above.
	return true
}

func (c *telCache) stageAttachment(e *telAttachmentEntry, a *tgbridge.Attachment) *attachmentWrite {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pendingAttachments[e.indexKey()] != e || e.revoked {
		return nil
	}
	if !c.setAttachmentInfoLocked(e, a) {
		return nil
	}
	dir := attachmentDir(c.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil
	}
	f, err := os.CreateTemp(dir, ".part-")
	if err != nil {
		return nil
	}
	rand.Read(e.Key[:])
	e.File = "blob-" + rand.Text()
	sum := sha256.New()
	return &attachmentWrite{f: f, sum: sum, out: &cipher.StreamWriter{S: e.stream(), W: io.MultiWriter(f, sum)}}
}

func (c *telCache) finishAttachment(e *telAttachmentEntry, w *attachmentWrite, success bool) bool {
	if e == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	k := e.indexKey()
	active := c.pendingAttachments[k] == e
	if active {
		delete(c.pendingAttachments, k)
	}
	if w == nil {
		return false
	}
	err := w.f.Close()
	if !active || e.revoked || !success || w.failed || err != nil || w.n != e.Info.Size {
		if w.aead == nil {
			_ = os.Remove(w.f.Name())
		}
		return false
	}
	dir := attachmentDir(c.path)
	if w.aead == nil {
		if err := os.Rename(w.f.Name(), filepath.Join(dir, e.File)); err != nil {
			_ = os.Remove(w.f.Name())
			return false
		}
	}
	partial := c.data.Partials[k]
	delete(c.data.Partials, k)
	e.Digest = w.sum.Sum(nil)
	if c.data.Attachments == nil {
		c.data.Attachments = make(map[string]telAttachmentEntry)
	}
	old := c.data.Attachments[k]
	published := *e
	published.onRevoke = nil
	c.data.Attachments[k] = published
	if !c.saveLocked() {
		delete(c.data.Attachments, k)
		if old.File != "" {
			c.data.Attachments[k] = old
		}
		if partial.File != "" {
			c.data.Partials[k] = partial
		}
		if w.aead == nil {
			_ = os.Remove(filepath.Join(attachmentDir(c.path), e.File))
		}
		return false
	}
	if partial.File != "" && partial.File != e.File {
		_ = os.Remove(filepath.Join(dir, partial.File))
	}
	if old.File != "" && old.File != e.File {
		_ = os.Remove(filepath.Join(attachmentDir(c.path), old.File))
	}
	return true
}

func telAttachmentSize(cachePath string) int64 {
	dir := attachmentDir(cachePath)
	files, _ := os.ReadDir(dir)
	var size int64
	for _, f := range files {
		if strings.HasPrefix(f.Name(), "blob-") || strings.HasPrefix(f.Name(), "records-") {
			if st, err := f.Info(); err == nil && st.Mode().IsRegular() {
				size += st.Size()
			}
		}
	}
	return size
}

// A record contains the plaintext length, a random XChaCha20 nonce, and an
// AEAD ciphertext. Each file has an independent sealed key. Authenticating
// the logical offset prevents record reordering or splicing. Even a torn
// record replaced at the same offset gets a fresh 192-bit nonce.
const attachmentRecordLimit = 128 << 10
const attachmentHeader = 4 + chacha20poly1305.NonceSizeX

var errAttachmentRecord = errors.New("invalid attachment record")
var errAttachmentStorage = errors.New("attachment checkpoint storage failed")

type attachmentFrames struct {
	f                 *os.File
	aead              cipher.AEAD
	sum               hash.Hash
	size, n, physical int64
	buf, remaining    []byte
}

func newAttachmentFrames(f *os.File, e *telAttachmentEntry, sum hash.Hash) *attachmentFrames {
	aead, _ := chacha20poly1305.NewX(e.Key[:])
	return &attachmentFrames{f: f, aead: aead, sum: sum, size: e.Info.Size}
}

func (r *attachmentFrames) next() error {
	var header [attachmentHeader]byte
	if _, err := io.ReadFull(r.f, header[:]); err != nil {
		return err
	}
	n := int64(binary.BigEndian.Uint32(header[:4]))
	if n == 0 || n > attachmentRecordLimit || n > r.size-r.n {
		return errAttachmentRecord
	}
	length := int(n) + r.aead.Overhead()
	if cap(r.buf) < length {
		r.buf = make([]byte, length)
	}
	b := r.buf[:length]
	if _, err := io.ReadFull(r.f, b); err != nil {
		return err
	}
	// Hash only whole authenticated frames. Open decrypts in place when no
	// ciphertext digest is needed (the usual local read path).
	dst := r.remaining[:0]
	if r.sum == nil {
		dst = b[:0]
	}
	plain, err := r.aead.Open(dst, header[4:], b, binary.BigEndian.AppendUint64(nil, uint64(r.n)))
	if err != nil {
		return errAttachmentRecord
	}
	if r.sum != nil {
		r.sum.Write(header[:])
		r.sum.Write(b)
	}
	r.n += n
	r.physical += int64(len(header) + length)
	r.remaining = plain
	return nil
}

func (r *attachmentFrames) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.remaining) == 0 {
		if err := r.next(); err != nil {
			if err == io.EOF && r.n != r.size {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
	}
	n := copy(p, r.remaining)
	r.remaining = r.remaining[n:]
	return n, nil
}

// scan leaves the verified prefix and digest available even for a torn or
// unauthentic tail. A device I/O error must never cause truncation.
func (r *attachmentFrames) scan() error {
	for {
		err := r.next()
		if err == nil {
			continue
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF || err == errAttachmentRecord {
			return nil
		}
		return err
	}
}

func (c *telCache) removePartialLocked(k string) {
	if e, ok := c.data.Partials[k]; ok {
		delete(c.data.Partials, k)
		_ = os.Remove(filepath.Join(attachmentDir(c.path), e.File))
	}
}
func (c *telCache) revokeAttachmentLocked(k string) {
	if e := c.pendingAttachments[k]; e != nil {
		delete(c.pendingAttachments, k)
		if e.onRevoke != nil {
			e.onRevoke()
		}
	}
}
func (c *telCache) bindAttachmentCancel(e *telAttachmentEntry, cancel context.CancelFunc) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e == nil || c.pendingAttachments[e.indexKey()] != e || e.revoked {
		return false
	}
	e.onRevoke = cancel
	return true
}
func (c *telCache) discardAttachmentPartial(e *telAttachmentEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e != nil && c.pendingAttachments[e.indexKey()] == e && !e.revoked {
		c.removePartialLocked(e.indexKey())
		c.revokeAttachmentLocked(e.indexKey())
		c.saveLocked()
	}
}

func (c *telCache) partialFile(e *telAttachmentEntry, a *tgbridge.Attachment) (*os.File, telAttachmentEntry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := e.indexKey()
	if c.pendingAttachments[k] != e || e.revoked || a.Size < 0 {
		return nil, telAttachmentEntry{}, tgbridge.ErrAttachmentUnavailable
	}
	if !c.setAttachmentInfoLocked(e, a) {
		return nil, telAttachmentEntry{}, tgbridge.ErrAttachmentUnavailable
	}
	dir := attachmentDir(c.path)
	part, ok := c.data.Partials[k]
	if ok && part.Info.MediaID != 0 && part.Info == e.Info {
		f, err := os.OpenFile(filepath.Join(dir, part.File), os.O_RDWR, 0)
		if err == nil {
			e.Key, e.File, e.Framed = part.Key, part.File, true
			return f, part, nil
		}
		if !os.IsNotExist(err) {
			return nil, part, err
		}
	}
	c.removePartialLocked(k)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, part, err
	}
	f, err := os.CreateTemp(dir, "records-")
	if err != nil {
		return nil, part, err
	}
	e.File, e.Framed = filepath.Base(f.Name()), true
	rand.Read(e.Key[:])
	part = *e
	part.measured = true
	part.onRevoke = nil
	if c.data.Partials == nil {
		c.data.Partials = make(map[string]telAttachmentEntry)
	}
	c.data.Partials[k] = part
	if !c.saveLocked() {
		f.Close()
		c.removePartialLocked(k)
		return nil, part, errAttachmentStorage
	}
	return f, part, nil
}

func (c *telCache) resumeAttachment(e *telAttachmentEntry, a *tgbridge.Attachment) (*attachmentWrite, int64, error) {
	if e == nil || a == nil {
		return nil, 0, tgbridge.ErrAttachmentUnavailable
	}
	f, part, err := c.partialFile(e, a)
	if err != nil {
		if errors.Is(err, tgbridge.ErrAttachmentUnavailable) {
			return nil, 0, err
		}
		return nil, 0, errors.Join(errAttachmentStorage, err)
	}
	sum := sha256.New()
	r := newAttachmentFrames(f, &part, sum)
	if err = r.scan(); err == nil {
		err = f.Truncate(r.physical)
	}
	if err == nil {
		_, err = f.Seek(r.physical, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, 0, errors.Join(errAttachmentStorage, err)
	}
	w := &attachmentWrite{cache: c, entry: e, f: f, sum: sum, n: r.n, aead: r.aead}
	if !w.updateProgress() {
		f.Close()
		return nil, 0, tgbridge.ErrAttachmentUnavailable
	}
	return w, w.n, nil
}

// The disk operation runs outside the cache mutex. Revocation unlinks this
// generation's file and prevents both progress updates and publication.
func (w *attachmentWrite) updateProgress() bool {
	c := w.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	k := w.entry.indexKey()
	if c.pendingAttachments[k] != w.entry || w.entry.revoked {
		return false
	}
	part := c.data.Partials[k]
	part.received, part.measured = w.n, true
	c.data.Partials[k] = part
	return true
}

func (w *attachmentWrite) writeFrames(p []byte) (int, error) {
	if w.failed || int64(len(p)) > w.entry.Info.Size-w.n {
		w.failed = true
		return 0, errAttachmentStorage
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), attachmentRecordLimit)
		length := attachmentHeader + n + w.aead.Overhead()
		if cap(w.buf) < length {
			w.buf = make([]byte, length)
		}
		header := w.buf[:attachmentHeader]
		binary.BigEndian.PutUint32(header[:4], uint32(n))
		rand.Read(header[4:])
		frame := w.aead.Seal(header, header[4:], p[:n], binary.BigEndian.AppendUint64(nil, uint64(w.n)))
		if _, err := w.f.Write(frame); err != nil {
			w.failed = true
			return written, errors.Join(errAttachmentStorage, err)
		}
		if err := w.f.Sync(); err != nil {
			w.failed = true
			return written, errors.Join(errAttachmentStorage, err)
		}
		w.sum.Write(frame)
		w.n += int64(n)
		written += n
		if !w.updateProgress() {
			w.failed = true
			return written, tgbridge.ErrAttachmentUnavailable
		}
		p = p[n:]
	}
	return written, nil
}

func (c *telCache) checkpointAttachment(e *telAttachmentEntry, w *attachmentWrite) error {
	if w != nil {
		if err := w.f.Close(); err != nil {
			return errors.Join(errAttachmentStorage, err)
		}
		if w.failed {
			return errAttachmentStorage
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e == nil || c.pendingAttachments[e.indexKey()] != e || e.revoked {
		return tgbridge.ErrAttachmentUnavailable
	}
	return nil
}

func (c *telCache) attachmentProgress(p tgbridge.Peer, id int, variants ...telAttachmentVariant) (int64, int64, bool) {
	e := newTelAttachmentEntry(p, id, variants)
	k := e.indexKey()
	c.mu.Lock()
	defer c.mu.Unlock()
	peer, _ := c.peerLocked(e.PeerKey)
	if p.Protected || peer.Protected {
		return 0, 0, false
	}
	if complete, ok := c.data.Attachments[k]; ok && !complete.invalid {
		return complete.Info.Size, complete.Info.Size, true
	}
	if reader := c.openSharedStickerLocked(e); reader != nil {
		reader.Close()
		return reader.info.Size, reader.info.Size, true
	}
	part, ok := c.data.Partials[k]
	if !ok {
		return 0, 0, false
	}
	if !part.measured {
		c.mu.Unlock()
		f, err := os.Open(filepath.Join(attachmentDir(c.path), part.File))
		var n int64
		if err == nil {
			r := newAttachmentFrames(f, &part, nil)
			err = r.scan()
			n = r.n
			f.Close()
		}
		c.mu.Lock()
		now := c.data.Partials[k]
		if now.File != part.File {
			return 0, 0, false
		}
		if !now.measured && err == nil {
			now.received, now.measured = n, true
			c.data.Partials[k] = now
		}
		part = now
	}
	return part.received, part.Info.Size, false
}
