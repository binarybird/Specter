package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/testmcp/image"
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

// The container runtime may still be making a container for a process that was
// killed, and finish after the next one has started.
func TestLateLeftovers(t *testing.T) {
	address, box := image.Runtime(t), image.Load(t)
	init := image.Build(t, "../sandbox/testdata/init")
	_, stop, err := openContainers(t.Context(), address, "late", slog.New(slog.DiscardHandler), init)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	sum := sha256.Sum256([]byte("containers of late"))
	label := "dev.specter.owner=" + hex.EncodeToString(sum[:8])
	image.Leave(t, box, label)
	for start := time.Now(); image.Count(t, label) != 0; time.Sleep(100 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("it is still there")
		}
	}
}
