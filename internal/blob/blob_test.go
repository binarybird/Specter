package blob

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "blobs")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func stored(t *testing.T, dir string) (all []string) {
	t.Helper()
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			all = append(all, path)
		}
		return err
	})
	return all
}

func put(t *testing.T, s *Store, text string) string {
	t.Helper()
	h, n, err := s.Put(strings.NewReader(text), 100)
	if err != nil || n != int64(len(text)) {
		t.Fatalf("%d, %v", n, err)
	}
	return h
}

func TestPut(t *testing.T) {
	s, dir := open(t)
	h := put(t, s, "hello")
	if put(t, s, "hello") != h || len(stored(t, dir)) != 1 {
		t.Errorf("stored %v", stored(t, dir))
	}
	r, err := s.Get(h)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if b, _ := io.ReadAll(r); string(b) != "hello" {
		t.Errorf("got %q", b)
	}
	if _, _, err := s.Put(strings.NewReader(strings.Repeat("x", 101)), 100); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	broken := io.MultiReader(strings.NewReader("half"), iotest.ErrReader(errors.New("cut off")))
	if _, _, err := s.Put(broken, 100); err == nil {
		t.Error("half a file was stored")
	}
	if len(stored(t, dir)) != 1 {
		t.Errorf("left behind: %v", stored(t, dir))
	}
	put(t, s, strings.Repeat("x", 100))
	for _, h := range []string{strings.Repeat("0", 64), "", "../../etc/passwd", "ab"} {
		if _, err := s.Get(h); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", h, err)
		}
	}
}

func TestSweep(t *testing.T) {
	s, dir := open(t)
	wanted, old, renewed, young := put(t, s, "wanted"), put(t, s, "old"), put(t, s, "renewed"), put(t, s, "young")
	past := time.Now().Add(-10 * time.Hour)
	for _, h := range []string{wanted, old, renewed} {
		if err := os.Chtimes(s.path(h), past, past); err != nil {
			t.Fatal(err)
		}
	}
	cut := filepath.Join(dir, "tmp", "cut-off")
	if err := errors.Join(os.WriteFile(cut, nil, 0o600), os.Chtimes(cut, past, past)); err != nil {
		t.Fatal(err)
	}
	put(t, s, "renewed")
	n, err := s.Sweep(func(h string) (bool, error) { return h == wanted, nil }, time.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Errorf("%d, %v", n, err)
	}
	for h, want := range map[string]bool{wanted: true, old: false, renewed: true, young: true} {
		r, err := s.Get(h)
		if (err == nil) != want {
			t.Errorf("%s: %v", h, err)
		}
		if err == nil {
			r.Close()
		}
	}
	if len(stored(t, dir)) != 3 {
		t.Errorf("left: %v", stored(t, dir))
	}
	// Content that somebody stores again while it is being looked at stays.
	os.Chtimes(s.path(wanted), past, past)
	s.Sweep(func(h string) (bool, error) {
		put(t, s, "wanted")
		return false, nil
	}, time.Now().Add(-time.Hour))
	if _, err := os.Stat(s.path(wanted)); err != nil {
		t.Error("deleted while it was stored again")
	}
}
