package main

import (
	"strings"
	"testing"
)

const sample = `package p

func f(xs []int) error {
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < len(xs); i++ {
	}
	if len(xs) > 9 {
		return nil
	}
	if err != nil {
		return err
	}
	return nil
}
`

func TestPlantedBugs(t *testing.T) {
	c, err := candidates("p/a.go", sample)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]string{}
	for _, b := range c {
		kinds[b.Kind] = apply(sample, "p/a.go", []Bug{b})
	}
	if len(c) != 3 || strings.Contains(kinds["missing unlock"], "Unlock") || !strings.Contains(kinds["off by one"], "i <= len(xs)") || strings.Contains(kinds["ignored error"], "return err") {
		t.Fatalf("%d candidates: %v", len(c), kinds)
	}
	if got := apply(sample, "p/a.go", c); strings.Contains(got, "Unlock") || !strings.Contains(got, "<= len") || strings.Contains(got, "return err") {
		t.Errorf("edits applied together: %s", got)
	}
}

func TestMatching(t *testing.T) {
	b := Bug{File: "node/node.go", Function: "spawn", Line: 100}
	for _, c := range []struct {
		file, fn string
		line     int
		want     bool
	}{
		{"/node/node.go", "other", 110, true},
		{"/node/node.go", "other", 111, false},
		{"node/node.go", "(*node).spawn", 70, true},
		{"node/node.go", "node.spawn()", 100, true},
		{"node/node.go", "spawn", 141, false},
		{"node/core.go", "spawn", 100, false},
	} {
		var f finding
		f.Data.File, f.Data.Function, f.Data.Line = c.file, c.fn, c.line
		if f.matches(b) != c.want {
			t.Errorf("%+v: want %v", c, c.want)
		}
	}
}
