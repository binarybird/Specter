package secret

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
	"testing/iotest"
)

const (
	hard   = `p@s:s/w"rd`
	hidden = "[secret:orders-db]"
)

func TestScrubForms(t *testing.T) {
	all := []Known{{"orders-db", hard}}
	for _, text := range []string{
		"postgres://{{user | urlencode}}:{{password | urlencode}}@db.internal/orders",
		"Basic {{concat(user, ':', password) | base64}}",
		`{"user": {{user | json}}, "password": {{password | json}}}`,
	} {
		tpl, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		v, err := tpl.Build(func(n string) string { return map[string]string{"user": "app<1>", "password": hard}[n] })
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, Known{"orders-db", v})
	}
	s := NewScrubber(append(all, Known{"spaced", "two words & more"}))
	for _, k := range all {
		quoted, _ := json.Marshal(k.Value)
		for name, form := range map[string]string{
			"as it is": k.Value, "in a URL": percent(k.Value, "0123456789ABCDEF"), "in a URL, lower case": percent(k.Value, "0123456789abcdef"),
			"base64": base64.StdEncoding.EncodeToString([]byte(k.Value)), "base64 without padding": base64.RawStdEncoding.EncodeToString([]byte(k.Value)),
			"base64url": base64.URLEncoding.EncodeToString([]byte(k.Value)), "base64url without padding": base64.RawURLEncoding.EncodeToString([]byte(k.Value)),
			"JSON": strings.Trim(quote(k.Value, false), `"`), "JSON for HTML": string(quoted[1 : len(quoted)-1]),
		} {
			if got, changed := s.Text("It is " + form + " today."); got != "It is "+hidden+" today." || !changed {
				t.Errorf("%s: %q", name, got)
			}
		}
	}
	if got, _ := s.Text("q=" + url.QueryEscape("two words & more")); got != "q=[secret:spaced]" {
		t.Error(got)
	}
	for _, text := range []string{"", "p@s:s", "nothing here", hard[1:]} {
		if got, changed := s.Text(text); got != text || changed {
			t.Errorf("%q became %q", text, got)
		}
	}
	var none *Scrubber
	if got, changed := none.Text(hard); got != hard || changed {
		t.Error("a nil scrubber changes text")
	}
}

func TestScrubOverlap(t *testing.T) {
	s := NewScrubber([]Known{{"outer", "abcdefgh-ijklmnop"}, {"inner", "abcdefgh"}, {"b", "same value"}, {"a", "same value"}, {"short", "1234567"}, {"empty", ""}})
	for in, want := range map[string]string{
		"abcdefgh-ijklmnop":   "[secret:outer]",
		"abcdefgh-ijklmno":    "[secret:inner]-ijklmno",
		"abcdefghabcdefgh":    "[secret:inner][secret:inner]",
		"aabcdefgh":           "a[secret:inner]",
		"same value":          "[secret:a]",
		"1234567 and nothing": "1234567 and nothing",
	} {
		if got, _ := s.Text(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestScrubJSON(t *testing.T) {
	s := NewScrubber([]Known{{"s", hard}, {"n", "nabcdefgh"}, {"d", "12345678"}})
	for in, want := range map[string]string{
		`{"a": [{"b": "x p@s:s\/w\"rd y"}], "z":1.50}`: `{"a": [{"b": "x [secret:s] y"}], "z":1.50}`,
		`{"\u0070@s:s/w\"rd": true}`:                   `{"[secret:s]": true}`,
		`[912345678, 123456789012345678901234567890]`:  `["9[secret:d]", "[secret:d]90[secret:d]90[secret:d]90"]`,
		`[98765432109876543210, 1e400, "\nabcdefgh"]`:  `[98765432109876543210, 1e400, "\nabcdefgh"]`,
		`"<b>"`: `"<b>"`,
	} {
		got, changed, err := s.JSON(json.RawMessage(in))
		if err != nil || string(got) != want || changed != (in != want) || !json.Valid(got) {
			t.Errorf("%s: got %s %v %v, want %s", in, got, changed, err, want)
		}
	}
	if _, _, err := s.JSON(json.RawMessage(`{"a": `)); err == nil {
		t.Error("accepted broken JSON")
	}
	if got, _, err := s.JSON(nil); got != nil || err != nil {
		t.Errorf("nothing became %q %v", got, err)
	}
}

func TestScrubReader(t *testing.T) {
	const value = "a secret value"
	s := NewScrubber([]Known{{"s", value}})
	for at := range len(value) + 1 {
		r := io.MultiReader(strings.NewReader("before "+value[:at]), strings.NewReader(value[at:]+" after"))
		if _, err := io.ReadAll(s.Reader(iotest.OneByteReader(r))); !errors.Is(err, ErrFound) || strings.Contains(err.Error(), value) || !strings.Contains(err.Error(), "secret s") {
			t.Errorf("split at %d: %v", at, err)
		}
	}
	// Wherever it lies in a large file, too.
	for _, at := range []int{chunk - 1, chunk - len(value), chunk - len(value) + 1, 2*chunk - 5, 3 * chunk} {
		text := strings.Repeat("x", at) + value + strings.Repeat("y", 100)
		if _, err := io.ReadAll(s.Reader(strings.NewReader(text))); !errors.Is(err, ErrFound) {
			t.Errorf("at %d: %v", at, err)
		}
	}
	big := bytes.Repeat([]byte("some a secret text\n"), 50<<20/19)
	got, err := io.ReadAll(s.Reader(iotest.HalfReader(bytes.NewReader(big))))
	if err != nil || !bytes.Equal(got, big) {
		t.Errorf("read %d bytes of %d, %v", len(got), len(big), err)
	}
	broken := errors.New("broken")
	if got, err := io.ReadAll(s.Reader(io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(broken)))); string(got) != "abc" || err != broken {
		t.Errorf("%q %v", got, err)
	}
}

func TestPartlyEncoded(t *testing.T) {
	s := NewScrubber([]Known{{"name", "p@s:s/word!"}, {"percent", "50%41 off+more"}})
	for in, want := range map[string]string{
		"x p%40s:s/word! y":      "x [secret:name] y",
		"p@s%3as%2Fword!":        "[secret:name]",
		"%70@s:s/word!":          "[secret:name]",
		"%70%40%73:s/wor%64%21!": "[secret:name]!",
		"50%41 off+more":         "[secret:percent]",
		"50%2541+off%2Bmore":     "[secret:percent]",
		"100% sure":              "100% sure",
		"%zz %4 %":               "%zz %4 %",
		"a%20b and p%40s:s/wor%": "a%20b and p%40s:s/wor%",
	} {
		if got, _ := s.Text(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	const text = "before p%40s%3As%2Fword! after"
	for at := range len(text) {
		r := io.MultiReader(strings.NewReader(text[:at]), strings.NewReader(text[at:]))
		if _, err := io.ReadAll(s.Reader(iotest.OneByteReader(r))); !errors.Is(err, ErrFound) {
			t.Errorf("split at %d: %v", at, err)
		}
	}
	for _, at := range []int{chunk - 1, chunk - 3, chunk - 10, chunk - 17, chunk} {
		if _, err := io.ReadAll(s.Reader(strings.NewReader(strings.Repeat("x", at) + "p%40s%3As%2Fword!"))); !errors.Is(err, ErrFound) {
			t.Errorf("at %d: %v", at, err)
		}
	}
}
