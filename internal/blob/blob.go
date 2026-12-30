// Package blob stores files that never change, named by the SHA-256 of their
// content.
package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

var (
	ErrTooLarge = errors.New("the content is too large")
	ErrNotFound = errors.New("there is no such content")
)

type Store struct {
	dir string
	mu  sync.Mutex // held while a file gets its name, a new age, or is deleted
}

func Open(dir string) (*Store, error) {
	return &Store{dir: dir}, os.MkdirAll(filepath.Join(dir, "tmp"), 0o700)
}

func (s *Store) path(hash string) string { return filepath.Join(s.dir, hash[:2], hash) }

var validHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Put stores content of at most max bytes. Once it returns, the content is on
// disk. Content that exists already counts as new again for Sweep.
func (s *Store) Put(r io.Reader, max int64) (hash string, size int64, err error) {
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(f.Name()) // fails once it is renamed
	defer f.Close()
	sum := sha256.New()
	size, err = io.Copy(io.MultiWriter(f, sum), io.LimitReader(r, max+1))
	if err != nil {
		return "", 0, err
	}
	if size > max {
		return "", 0, ErrTooLarge
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return "", 0, err
	}
	hash = hex.EncodeToString(sum.Sum(nil))
	path := s.path(hash)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if err := os.Chtimes(path, now, now); err == nil {
		return hash, size, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", 0, err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return "", 0, err
	}
	return hash, size, errors.Join(syncDir(filepath.Dir(path)), syncDir(s.dir))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (s *Store) Get(hash string) (io.ReadCloser, error) {
	if !validHash.MatchString(hash) {
		return nil, ErrNotFound
	}
	f, err := os.Open(s.path(hash))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Sweep deletes content that was last stored before a time and that keep does
// not want, and says how much. It also removes what interrupted writes left.
func (s *Store) Sweep(keep func(hash string) (bool, error), olderThan time.Time) (deleted int, err error) {
	old := func(path string) bool {
		i, err := os.Stat(path)
		return err == nil && i.ModTime().Before(olderThan)
	}
	err = filepath.WalkDir(s.dir, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() || !old(path) {
			return err
		}
		if filepath.Base(filepath.Dir(path)) == "tmp" {
			return os.Remove(path)
		}
		if !validHash.MatchString(d.Name()) {
			return nil // not ours
		}
		if wanted, err := keep(d.Name()); err != nil || wanted {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !old(path) { // somebody stored it again just now
			return nil
		}
		deleted++
		return os.Remove(path)
	})
	return deleted, err
}
