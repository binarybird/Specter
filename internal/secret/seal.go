package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Master protects the key of each stored value.
type Master struct{ key [32]byte }

func (m *Master) String() string   { return "[master key]" }
func (m *Master) GoString() string { return "[master key]" }

var ErrNoMaster = errors.New("there is no master key")

// OpenMaster reads the key from a file, and makes the file if it may.
func OpenMaster(path string, create bool) (*Master, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, ErrNoMaster
		}
		return newMaster(path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("other users may read the master key: run chmod 600 %s", path)
	}
	text := make([]byte, 100)
	n, _ := f.Read(text)
	b, err := hex.DecodeString(strings.TrimSpace(string(text[:n])))
	m := &Master{}
	if err != nil || copy(m.key[:], b) != 32 || len(b) != 32 {
		return nil, fmt.Errorf("%s does not hold a master key, which is 64 hex digits", path)
	}
	return m, nil
}

// newMaster writes a file that is either whole or absent.
func newMaster(path string) (*Master, error) {
	m := &Master{}
	rand.Read(m.key[:])
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(hex.EncodeToString(m.key[:]) + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return nil, err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return nil, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	return m, errors.Join(dir.Sync(), dir.Close())
}

// derive makes a key for one purpose, so that the master key does nothing else.
func (m *Master) derive(purpose string) []byte {
	k, err := hkdf.Key(sha256.New, m.key[:], nil, "specter "+purpose, 32)
	if err != nil {
		panic(err) // the length is fixed
	}
	return k
}

func (m *Master) mac(purpose string, b []byte) []byte {
	h := hmac.New(sha256.New, m.derive(purpose))
	h.Write(b)
	return h.Sum(nil)
}

// ID tells master keys apart, and gives nothing away.
func (m *Master) ID() string { return hex.EncodeToString(m.mac("id", nil))[:16] }

// Tag identifies content to whoever holds the key, and tells others nothing.
func (m *Master) Tag(b []byte) string { return hex.EncodeToString(m.mac("tag", b)) }

// Sealed is an encrypted value. Its own key is encrypted by the master key.
type Sealed struct {
	Master     string
	Key, Value []byte // each begins with its nonce
}

func gcm(key []byte) cipher.AEAD {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // the length is fixed
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return g
}

func encrypt(key, b []byte, bound string) []byte {
	g := gcm(key)
	nonce := make([]byte, g.NonceSize())
	rand.Read(nonce)
	return g.Seal(nonce, nonce, b, []byte(bound))
}

func decrypt(key, b []byte, bound string) ([]byte, error) {
	g := gcm(key)
	if len(b) < g.NonceSize() {
		return nil, errors.New("too short")
	}
	return g.Open(nil, b[:g.NonceSize()], b[g.NonceSize():], []byte(bound))
}

// Seal encrypts a value so that it opens only with the same bound text.
func (m *Master) Seal(value []byte, bound string) Sealed {
	key := make([]byte, 32)
	rand.Read(key)
	return Sealed{m.ID(), encrypt(m.derive("seal"), key, bound), encrypt(key, value, bound)}
}

func (m *Master) Open(s Sealed, bound string) ([]byte, error) {
	if s.Master != m.ID() {
		return nil, fmt.Errorf("a secret was encrypted with master key %s, and this is %s", s.Master, m.ID())
	}
	key, err := decrypt(m.derive("seal"), s.Key, bound)
	if err == nil && len(key) == 32 {
		var value []byte
		if value, err = decrypt(key, s.Value, bound); err == nil {
			return value, nil
		}
	}
	return nil, errors.New("a stored secret cannot be decrypted: it was changed or damaged")
}
