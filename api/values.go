// Package api holds the types and error codes of Specter's HTTP API, and
// nothing else. The API only grows: readers must ignore fields and values that
// they do not know.
package api

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Duration is written as a whole number and one unit: 30s, 10m, 4h or 90d.
type Duration time.Duration

var units = map[byte]time.Duration{'s': time.Second, 'm': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}

func ParseDuration(s string) (Duration, error) {
	// Zero is refused because an omitted field already means "none".
	bad := fmt.Errorf("%q is not a duration such as 30s, 10m, 4h or 90d", s)
	if len(s) < 2 {
		return 0, bad
	}
	unit, ok := units[s[len(s)-1]]
	n, err := strconv.ParseUint(s[:len(s)-1], 10, 63)
	if !ok || err != nil || n == 0 || n > uint64(math.MaxInt64/int64(unit)) {
		return 0, bad
	}
	return Duration(time.Duration(n) * unit), nil
}

func (d Duration) String() string {
	t := time.Duration(d)
	switch {
	case t == 0:
		return "0s"
	case t%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", t/(24*time.Hour))
	case t%time.Hour == 0:
		return fmt.Sprintf("%dh", t/time.Hour)
	case t%time.Minute == 0:
		return fmt.Sprintf("%dm", t/time.Minute)
	case t%time.Second == 0:
		return fmt.Sprintf("%ds", t/time.Second)
	}
	return t.String() // measured times only
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON also reads measured times such as 3.2s, which appear in
// statuses. The decoder refuses them in a spec.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%s is not a duration such as 30s, 10m, 4h or 90d", b)
	}
	v, err := ParseDuration(s)
	if err != nil {
		if measured, measuredErr := time.ParseDuration(s); measuredErr == nil {
			v, err = Duration(measured), nil
		}
	}
	if err == nil {
		*d = v
	}
	return err
}

// Size is written as a whole number of bytes, or with a unit: 50Mi or 5Gi.
type Size int64

var sizeUnits = []struct {
	name  string
	bytes int64
}{{"Ti", 1 << 40}, {"Gi", 1 << 30}, {"Mi", 1 << 20}, {"Ki", 1 << 10}}

func ParseSize(s string) (Size, error) {
	unit, number := int64(1), s
	for _, u := range sizeUnits {
		if n, ok := strings.CutSuffix(s, u.name); ok {
			unit, number = u.bytes, n
			break
		}
	}
	n, err := strconv.ParseUint(number, 10, 63)
	if err != nil || n == 0 || n > uint64(math.MaxInt64/unit) {
		return 0, fmt.Errorf("%q is not a size such as 50Mi or 5Gi", s)
	}
	return Size(int64(n) * unit), nil
}

func (s Size) String() string {
	for _, u := range sizeUnits {
		if s != 0 && int64(s)%u.bytes == 0 {
			return fmt.Sprintf("%d%s", int64(s)/u.bytes, u.name)
		}
	}
	return strconv.FormatInt(int64(s), 10)
}

func (s Size) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

func (s *Size) UnmarshalJSON(b []byte) error {
	text := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &text); err != nil {
			return err
		}
	}
	v, err := ParseSize(text)
	if err == nil {
		*s = v
	}
	return err
}

// Key names an object.
type Key struct {
	Project string `json:"project"`
	Kind    string `json:"kind"`
	Name    string `json:"name"`
}

func (k Key) String() string { return k.Kind + " " + k.Name }

// Budget limits work. Zero means no limit.
type Budget struct {
	Tokens       int64    `json:"tokens,omitempty"`
	CachedTokens int64    `json:"cachedTokens,omitempty"`
	Turns        int64    `json:"turns,omitempty"`
	ActiveTime   Duration `json:"activeTime,omitempty"`
}

// List is an answer with all of something.
type List[T any] struct {
	Items []T `json:"items"`
}

// Page is a list that may go on.
type Page[T any] struct {
	Items []T    `json:"items"`
	More  bool   `json:"more"`
	Next  string `json:"next,omitempty"` // in some lists, what to ask for as after to go on
}

// Version says what a server is and can do.
type Version struct {
	Version  string   `json:"version"`
	API      string   `json:"api"`
	Features []string `json:"features"` // that not every server with this API has
}
