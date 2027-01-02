package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                        "plain",
		"a\x1b[31mred\x1b[0m":          "a[31mred[0m",
		"\x1b]0;title\x07x":            "]0;titlex",
		"a\u009b2Jb":                   "a2Jb",
		"evil\u202etxt.exe\u2066":      "eviltxt.exe",
		"hid\u200bden\U000e0041\ufeff": "hidden",
		"two\r\nlines\rhere":           "two\nlines\nhere",
		"a\tb":                         "a    b",
		"para\u2029graph":              "para\ngraph",
		"bad\xffbyte":                  "bad\ufffdbyte",
		"👩‍💻":                          "👩‍💻",
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%q) = %q, want %q", in, got, want)
		}
	}
	if got := line(" two\n\nlines\there "); got != "two lines here" {
		t.Errorf("%q", got)
	}
}

func TestFit(t *testing.T) {
	for _, s := range []string{"", "short", "exactly ten", strings.Repeat("long ", 20), "日本語のテキスト", bold.Render("styled text that is long")} {
		for _, w := range []int{0, 1, 2, 9, 10, 40} {
			if got := ansi.StringWidth(fit(s, w)); got != w {
				t.Errorf("fit(%q, %d) is %d wide", s, w, got)
			}
		}
	}
	if got := fit("abcdef", 4); got != "abc…" {
		t.Errorf("%q", got)
	}
}

func TestWrap(t *testing.T) {
	if got := strings.Join(wrap("one two three\n\nfour", 8), "|"); got != "one two|three||four" {
		t.Errorf("%q", got)
	}
	for _, l := range wrap(strings.Repeat("x", 50)+" 日本語日本語日本語 "+strings.Repeat("-", 30), 7) {
		if ansi.StringWidth(l) > 7 {
			t.Errorf("%q is too wide", l)
		}
	}
	if got := strings.Join(wrap("text", 0), "|"); got != "te|xt" {
		t.Errorf("%q", got)
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1.0k", 12345: "12k", 999_999: "1.0M", 1_240_000: "1.2M", 52_000_000: "52M", 3_100_000_000: "3.1G"} {
		if got := count(n); got != want {
			t.Errorf("count(%d) = %q, want %q", n, got, want)
		}
	}
	for s, want := range map[string]int64{"500": 500, "20k": 20_000, "1.5M": 1_500_000, "2g": 2_000_000_000} {
		if got, err := parseCount(s); err != nil || got != want {
			t.Errorf("parseCount(%q) = %d, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "k", "-1", "0", "1.0001", "NaN", "Inf", "1e99", "99999999999G", "0x10"} {
		if got, err := parseCount(s); err == nil {
			t.Errorf("parseCount(%q) = %d", s, got)
		}
	}
}
