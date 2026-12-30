package model

import (
	"fmt"
	"io"
	"log/slog"
)

// Key is a provider's key. It does not show its value, however it is printed.
// The pointer keeps it hidden even inside a private field, where the methods
// below are not used.
type Key struct{ value *string }

const hiddenKey = "[secret]"

func NewKey(value string) Key { return Key{&value} }

// Value returns the key itself, or nothing if none is needed.
func (k Key) Value() string {
	if k.value == nil {
		return ""
	}
	return *k.value
}

func (Key) String() string               { return hiddenKey }
func (Key) GoString() string             { return hiddenKey }
func (Key) Format(f fmt.State, _ rune)   { io.WriteString(f, hiddenKey) }
func (Key) LogValue() slog.Value         { return slog.StringValue(hiddenKey) }
func (Key) MarshalJSON() ([]byte, error) { return []byte(`"` + hiddenKey + `"`), nil }
