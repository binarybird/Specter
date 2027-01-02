package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConsole(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	want(t, specter("console"), 1, "specter-console", "go build -C console -o ../bin/")
	program := "#!/bin/sh\necho \"got $# $1 $2\"\necho trouble >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, "specter-console"), []byte(program), 0o700); err != nil {
		t.Fatal(err)
	}
	want(t, specter("console", "--project", "my shop"), 7, "got 2 --project my shop", "trouble")
}
