package control

import (
	"archive/tar"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

const (
	maxPushed  = 50_000 // files
	maxMessage = 4 << 10
)

// Pushed says what a push changed on main. Without changes, From is To.
type Pushed struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Files   int    `json:"files"` // that were sent
	Added   int    `json:"added"`
	Changed int    `json:"changed"`
	Deleted int    `json:"deleted"`
}

// sentFile is a file of a push, in a temporary folder.
type sentFile struct{ path, name, hash string }

// PushFiles puts the files of a tar stream on main. With remove, files that are
// not in it are deleted. Sending the same files again changes nothing.
func (c *Control) PushFiles(ctx context.Context, by Caller, k spec.Key, content io.Reader, message string, remove bool) (Pushed, error) {
	var p Pushed
	sp, _, err := c.lookAt(ctx, Looking{Workspace: k})
	if err != nil {
		return p, err
	}
	if message == "" {
		message = "Push files"
	}
	if len(message) > maxMessage || !utf8.ValidString(message) {
		return p, refuse("InvalidRequest", "a message must be text of %d bytes at most", maxMessage)
	}
	repo, err := c.repo(ctx, sp.uid)
	if err != nil {
		return p, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(c.repoDir(sp.uid)), "new-") // which Open removes if this is interrupted
	if err != nil {
		return p, err
	}
	defer os.RemoveAll(tmp)
	known, err := c.scrubber(ctx, c.db, k.Project, true)
	if err != nil {
		return p, err
	}
	message, _ = known.Text(message)
	files, err := receive(tmp, content, sp.spec.Files, known)
	if err != nil {
		return p, err
	}
	leave, err := c.turns.enter(ctx, sp.uid, mainBranch)
	if err != nil {
		return p, err
	}
	defer leave()
	author := gitrepo.Author{Name: by.Actor.Name}
	for range attempts {
		if p, err = c.preparePush(ctx, repo, sp, files, author, message, remove); err != nil || p.From == p.To {
			return p, err
		}
		w := &write{actor: by.Actor, operation: uuid.NewString(), request: by.RequestID}
		err := c.transact(ctx, w, func() error {
			if err := w.moveBranch(ctx, sp, "", p.From, p.To, author); err != nil {
				return err
			}
			return w.audit(ctx, audit.Entry{Stream: k.Project, Action: "workspace.pushed", Outcome: "succeeded",
				Target:  audit.Target{Kind: "Workspace", ID: sp.uid, Name: sp.name},
				Details: map[string]any{"from": p.From, "to": p.To, "added": p.Added, "changed": p.Changed, "deleted": p.Deleted}})
		})
		if errors.Is(err, errMoved) {
			continue
		}
		if err == nil {
			c.publishBranch(ctx, repo, sp.uid, mainBranch)
		}
		return p, wrap(err)
	}
	return p, busyBranch()
}

// receive stores the files of a tar stream in a folder. It takes regular files
// only, and none of their names from the stream.
func receive(dir string, content io.Reader, limits spec.Files, known *secret.Scrubber) ([]sentFile, error) {
	var files []sentFile
	var total int64
	for r := tar.NewReader(content); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, refuse("InvalidRequest", "the files are not a complete tar stream: %v", err)
		}
		if name, found := known.Find(h.Name); found {
			return nil, SecretDetected("the path of a file", name)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return nil, refuse("InvalidRequest", "%q is not a regular file", h.Name)
		}
		path, err := spec.CleanPath(h.Name)
		if err != nil {
			return nil, refuse("InvalidPath", "%v", err)
		}
		if h.Size > int64(limits.MaxFileSize) {
			return nil, refuse("FileTooLarge", "%s has %d bytes, and a file may have %s at most", path, h.Size, limits.MaxFileSize)
		}
		if total += h.Size; total > int64(limits.MaxSize) {
			return nil, refuse("WorkspaceFull", "the files take more than the workspace's limit of %s", limits.MaxSize)
		}
		if len(files) == maxPushed {
			return nil, refuse("WorkspaceFull", "one push has %d files at most", maxPushed)
		}
		f := sentFile{path: path, name: filepath.Join(dir, fmt.Sprint(len(files)))}
		if f.hash, err = store(f.name, known.Reader(r), h.Size); err != nil {
			if errors.Is(err, secret.ErrFound) {
				err = refuse("SecretDetected", "%s holds %v. Nothing was stored", path, err)
			}
			return nil, err
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, refuse("InvalidRequest", "there are no files to push")
	}
	return files, nil
}

// store writes a file, and returns the name that Git would give its content.
func store(name string, content io.Reader, size int64) (string, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	sum := sha1.New()
	fmt.Fprintf(sum, "blob %d\x00", size)
	_, err = io.Copy(io.MultiWriter(f, sum), content)
	var ours *fs.PathError
	if err != nil && !errors.As(err, &ours) && !errors.Is(err, secret.ErrFound) {
		err = refuse("InvalidRequest", "the files were cut off: %v", err)
	}
	return hex.EncodeToString(sum.Sum(nil)), errors.Join(err, f.Close())
}

// preparePush writes a commit with what differs from main.
func (c *Control) preparePush(ctx context.Context, repo *gitrepo.Repo, sp space, files []sentFile, by gitrepo.Author, message string, remove bool) (Pushed, error) {
	p := Pushed{Files: len(files)}
	head, err := branchCommit(ctx, c.db, sp.uid, mainBranch)
	if err != nil {
		return p, err
	}
	p.From, p.To = head, head
	before, err := repo.List(ctx, head, nil)
	if err != nil {
		return p, err
	}
	have := map[string]gitrepo.File{}
	for _, f := range before {
		have[f.Path] = f
	}
	var changes []gitrepo.Change
	var adding int64
	sent := map[string]bool{}
	for _, f := range files {
		if sent[f.path] {
			return p, refuse("InvalidPath", "%s is there twice", f.path)
		}
		sent[f.path] = true
		old, exists := have[f.path]
		if exists && old.Is(f.hash) {
			continue
		}
		if exists {
			p.Changed++
		} else {
			p.Added++
		}
		i, err := os.Stat(f.name)
		if err != nil {
			return p, err
		}
		adding += i.Size()
		changes = append(changes, gitrepo.Change{Path: f.path, Content: &lazyFile{name: f.name}})
	}
	if remove {
		for _, f := range before {
			if !sent[f.Path] {
				p.Deleted++
				changes = append(changes, gitrepo.Change{Path: f.Path, Delete: true})
			}
		}
	}
	if len(changes) == 0 {
		return p, nil
	}
	if err := checkRoom(ctx, repo, sp, adding); err != nil {
		return p, err
	}
	p.To, err = repo.Commit(ctx, head, changes, by, strings.TrimSpace(message))
	return p, fileError(err)
}

// lazyFile is open only while it is read, since a push may have many files.
type lazyFile struct {
	name string
	f    *os.File
}

func (l *lazyFile) Read(b []byte) (int, error) {
	if l.f == nil {
		var err error
		if l.f, err = os.Open(l.name); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Read(b)
	if err != nil {
		l.f.Close()
	}
	return n, err
}
