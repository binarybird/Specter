package ui

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The terminal's own 16 colours, which fit any background.
var (
	plain  = lipgloss.NewStyle()
	bold   = plain.Bold(true)
	faint  = plain.Faint(true)
	red    = plain.Foreground(lipgloss.Color("1"))
	green  = plain.Foreground(lipgloss.Color("2"))
	yellow = plain.Foreground(lipgloss.Color("3"))
	cyan   = plain.Foreground(lipgloss.Color("6"))
	chosen = plain.Reverse(true)
)

// clean removes what could control the terminal or mislead the reader, because
// much of what is shown was written by a model. Joiners stay, for emoji.
func clean(s string) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "\ufffd"), "\r\n", "\n")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("    ")
		case r == '\u200c' || r == '\u200d':
			b.WriteRune(r)
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// line is clean text on one line.
func line(s string) string { return strings.Join(strings.Fields(clean(s)), " ") }

// fit cuts or fills a line, so that it takes exactly this width.
func fit(s string, width int) string {
	if width <= 0 {
		return ""
	}
	s = ansi.Truncate(s, width, "…")
	return s + strings.Repeat(" ", max(0, width-ansi.StringWidth(s)))
}

// wrap breaks text into lines of at most this width, or of 2 for wide characters.
func wrap(s string, width int) []string {
	width = max(2, width)
	return strings.Split(ansi.Hardwrap(ansi.Wrap(s, width, ""), width, true), "\n") // Wrap alone lets hyphens stick out
}

// count writes a number in about three digits.
func count(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	v, unit := float64(n), ""
	for _, u := range []string{"k", "M", "G", "T"} {
		if v, unit = v/1000, u; v < 999.5 {
			break
		}
	}
	if v < 9.95 {
		return fmt.Sprintf("%.1f%s", v, unit)
	}
	return fmt.Sprintf("%.0f%s", v, unit)
}

// parseCount reads a number such as 500, 20k or 1.5M.
func parseCount(s string) (int64, error) {
	bad := fmt.Errorf("%q is not a number such as 500, 20k or 1.5M", s)
	number, factor := s, 1.0
	if n := len(s); n > 0 {
		if i := strings.IndexByte("kmg", s[n-1]|0x20); i >= 0 {
			number, factor = s[:n-1], math.Pow(1000, float64(i+1))
		}
	}
	if number == "" || strings.Trim(number, "0123456789.") != "" {
		return 0, bad
	}
	v, err := strconv.ParseFloat(number, 64)
	if v *= factor; err != nil || v < 1 || v > 1e15 || v != math.Trunc(v) {
		return 0, bad
	}
	return int64(v), nil
}

// exact writes a number in full, for decisions.
func exact(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func plural(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + one + "s"
}

func short(d time.Duration) string {
	switch d = max(d, 0); {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// tone is the colour of a phase or state. Unknown ones have none.
func tone(state string) lipgloss.Style {
	switch state {
	case "Running", "Active", "InReview", "claimed":
		return cyan
	case "Succeeded", "done", "Accepted", "succeeded", "set":
		return green
	case "Failed", "failed", "denied", "missing":
		return red
	case "Blocked", "Paused", "Changed", "NotSeen":
		return yellow
	case "Idle", "Pending", "Queued", "Cancelled", "Stopped":
		return faint
	}
	return plain
}
