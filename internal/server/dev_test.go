package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestDevWithoutRuntime(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var out bytes.Buffer
	s, stop, err := openContainers(t.Context(), "", "tok", slog.New(slog.NewTextHandler(&out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if !strings.Contains(out.String(), "docs.docker.com/engine/security/rootless") || !strings.Contains(out.String(), "--containers") {
		t.Error(out.String())
	}
	if s == nil {
		t.Error("remote servers do not work")
	}

	// An address that somebody gives must be right.
	if _, _, err := openContainers(context.Background(), "unix:///none.sock", "tok", slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "none.sock") {
		t.Errorf("got %v", err)
	}
}
