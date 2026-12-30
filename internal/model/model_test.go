package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestKeyNeverPrinted(t *testing.T) {
	const value = "sk-very-secret"
	k := NewKey(value)
	if k.Value() != value || (Key{}).Value() != "" {
		t.Error("the value is lost")
	}
	r := Request{Model: "m", Key: k}
	hidden := struct{ key Key }{k}
	var out bytes.Buffer
	for _, v := range []any{k, &k, r, &r, []Key{k}, map[string]Key{"k": k}, hidden, &hidden} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			fmt.Fprintf(&out, verb+"\n", v)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Error(err)
		}
		out.Write(b)
		slog.New(slog.NewTextHandler(&out, nil)).Info("x", "v", v)
		slog.New(slog.NewJSONHandler(&out, nil)).Info("x", "v", v)
	}
	if s := out.String(); strings.Contains(s, "secret\"") || strings.Contains(s, "very") || strings.Contains(s, fmt.Sprintf("%x", value)) || !strings.Contains(s, "[secret]") {
		t.Error(s)
	}
}
