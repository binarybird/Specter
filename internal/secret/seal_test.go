package secret

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func master(t *testing.T) *Master {
	t.Helper()
	m, err := OpenMaster(filepath.Join(t.TempDir(), "master-key"), true)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSeal(t *testing.T) {
	m, value := master(t), []byte("correct horse battery")
	a := m.Seal(value, "s/password")
	b := m.Seal(value, "s/password")
	if bytes.Equal(a.Value, b.Value) || bytes.Equal(a.Key, b.Key) || bytes.Contains(a.Value, value) {
		t.Error("two seals are alike, or show the value")
	}
	if got, err := m.Open(a, "s/password"); err != nil || !bytes.Equal(got, value) {
		t.Errorf("%q %v", got, err)
	}
	bad := map[string]func() ([]byte, error){
		"another key's name": func() ([]byte, error) { return m.Open(a, "s/user") },
		"another master":     func() ([]byte, error) { return master(t).Open(a, "s/password") },
		"a changed value": func() ([]byte, error) {
			c := a
			c.Value = append([]byte{}, a.Value...)
			c.Value[len(c.Value)-1] ^= 1
			return m.Open(c, "s/password")
		},
		"keys exchanged": func() ([]byte, error) { return m.Open(Sealed{a.Master, b.Key, a.Value}, "s/password") },
		"cut off":        func() ([]byte, error) { return m.Open(Sealed{a.Master, a.Key[:5], a.Value}, "s/password") },
	}
	for name, open := range bad {
		if got, err := open(); err == nil || got != nil || strings.Contains(err.Error(), "horse") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}

func TestMasterFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "master-key")
	if _, err := OpenMaster(path, false); !errors.Is(err, ErrNoMaster) {
		t.Error(err)
	}
	m, err := OpenMaster(path, true)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Error(info.Mode())
	}
	again, err := OpenMaster(path, true)
	if err != nil || again.ID() != m.ID() || len(m.ID()) != 16 {
		t.Errorf("%v %v", again, err)
	}
	b, _ := os.ReadFile(path)
	if s := fmt.Sprintf("%v %+v %#v %s", m, m, m, m); strings.Count(s, "[master key]") != 4 || strings.Contains(s, strings.TrimSpace(string(b))) {
		t.Error(s)
	}
	os.Chmod(path, 0o640)
	if _, err := OpenMaster(path, true); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Error(err)
	}
	os.Chmod(path, 0o600)
	for _, text := range []string{"", "abcd\n", strings.Repeat("zz", 32) + "\n"} {
		os.WriteFile(path, []byte(text), 0o600)
		if _, err := OpenMaster(path, true); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
}
