package vehicles

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

var (
	ErrTooLarge    = errors.New("vehicles: file too large")
	ErrEmptyFile   = errors.New("vehicles: file is empty")
	ErrBlobMissing = errors.New("vehicles: stored file is missing")
	ErrBlobCorrupt = errors.New("vehicles: stored file does not match its SHA-256")
	shaPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// BlobStore keeps file bytes on disk under their SHA-256:
// <dir>/<first two hex digits>/<sha256>. The same content is stored once.
// Files are written to <dir>/tmp first and renamed into place, so a
// crash never leaves a partial file under a real name.
type BlobStore struct{ dir string }

func NewBlobStore(dir string) (*BlobStore, error) {
	if err := os.MkdirAll(filepath.Join(dir, "tmp"), 0o700); err != nil {
		return nil, err
	}
	return &BlobStore{dir: dir}, nil
}

func (b *BlobStore) path(sha string) string { return filepath.Join(b.dir, sha[:2], sha) }

// Stage copies r (at most max bytes) into a temporary file, hashing it
// on the way. Commit moves it into place; Discard removes it. The caller
// gets the bytes back too, for inspection (BINs are a few MiB).
type Staged struct {
	SHA256 string
	Size   int64
	Bytes  []byte
	tmp    string
	store  *BlobStore
}

func (b *BlobStore) Stage(r io.Reader, max int64) (*Staged, error) { return b.stage(r, max, true) }

// StageFile is Stage without keeping the bytes in memory, for large
// files (readings); Open reads the staged copy.
func (b *BlobStore) StageFile(r io.Reader, max int64) (*Staged, error) { return b.stage(r, max, false) }

func (b *BlobStore) stage(r io.Reader, max int64, keep bool) (*Staged, error) {
	f, err := os.CreateTemp(filepath.Join(b.dir, "tmp"), "upload-*")
	if err != nil {
		return nil, err
	}
	staged := &Staged{tmp: f.Name(), store: b}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(staged.tmp)
		}
	}()
	h := sha256.New()
	var buf limitedBuffer
	buf.max = max
	w := io.MultiWriter(f, h)
	if keep {
		w = io.MultiWriter(f, h, &buf)
	}
	n, err := io.Copy(w, io.LimitReader(r, max+1))
	if err != nil && !errors.Is(err, errOverLimit) {
		return nil, err
	}
	if n > max || errors.Is(err, errOverLimit) {
		return nil, fmt.Errorf("%w (limit %d bytes)", ErrTooLarge, max)
	}
	if n == 0 {
		return nil, ErrEmptyFile
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	staged.SHA256, staged.Size, staged.Bytes = hex.EncodeToString(h.Sum(nil)), n, buf.data
	ok = true
	return staged, nil
}

// Commit moves the staged file into place. If the content is already
// stored, the staged copy is simply removed.
func (s *Staged) Commit() error {
	final := s.store.path(s.SHA256)
	if _, err := os.Stat(final); err == nil {
		return os.Remove(s.tmp)
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o700); err != nil {
		return err
	}
	return os.Rename(s.tmp, final)
}

func (s *Staged) Discard() { os.Remove(s.tmp) }

// Open reads the staged (not yet committed) copy.
func (s *Staged) Open() (*os.File, error) { return os.Open(s.tmp) }

// Has reports whether a file is stored.
func (b *BlobStore) Has(sha string) bool {
	if !shaPattern.MatchString(sha) {
		return false
	}
	_, err := os.Stat(b.path(sha))
	return err == nil
}

// Open streams a stored file without checking its hash; the reader of a
// federated download checks it.
func (b *BlobStore) Open(sha string) (*os.File, int64, error) {
	if !shaPattern.MatchString(sha) {
		return nil, 0, ErrBlobMissing
	}
	f, err := os.Open(b.path(sha))
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, ErrBlobMissing
	}
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, st.Size(), nil
}

// Read returns a stored file's bytes after checking they still hash to
// sha, so corruption on disk is reported instead of served.
func (b *BlobStore) Read(sha string) ([]byte, error) {
	if !shaPattern.MatchString(sha) {
		return nil, ErrBlobMissing
	}
	data, err := os.ReadFile(b.path(sha))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobMissing
	}
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != sha {
		return nil, ErrBlobCorrupt
	}
	return data, nil
}

var errOverLimit = errors.New("over limit")

// limitedBuffer keeps a copy of what was written, up to max bytes.
type limitedBuffer struct {
	data []byte
	max  int64
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if int64(len(l.data)+len(p)) > l.max {
		return 0, errOverLimit
	}
	l.data = append(l.data, p...)
	return len(p), nil
}
