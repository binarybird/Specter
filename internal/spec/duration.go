package spec

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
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
