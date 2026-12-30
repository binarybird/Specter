package control

import (
	"context"
	"errors"
	"io"
	"mime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/blob"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/secret"
)

// Artifact is a file that never changes.
type Artifact struct {
	ID        string    `json:"id"` // such as a7, within its workspace
	Workspace string    `json:"workspace"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Size      int64     `json:"size"`
	Hash      string    `json:"hash"`
	Author    string    `json:"author"`
	Task      string    `json:"task,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// ArtifactText is an artifact as an agent reads it.
type ArtifactText struct {
	Artifact
	Line  int    `json:"line,omitempty"`
	Lines int    `json:"lines,omitempty"`
	More  bool   `json:"more,omitempty"`
	Text  string `json:"text,omitempty"`
	Note  string `json:"note,omitempty"`
}

const maxName = 200 // characters in the name of an artifact or work item

// cleanName checks a name for people and models to read.
func cleanName(what, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxName || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", refuse("InvalidRequest", "the name of %s must be one line of 1 to %d characters", what, maxName)
	}
	return name, nil
}

// numberOf reads an ID such as a7 or r12.
func numberOf(letter, id string) (int64, bool) {
	digits, ok := strings.CutPrefix(id, letter)
	n, err := strconv.ParseInt(digits, 10, 64)
	return n, ok && err == nil && n > 0 && strconv.FormatInt(n, 10) == digits
}

func idOf(letter string, n int64) string { return letter + strconv.FormatInt(n, 10) }

// PutArtifact stores content of any kind. An empty type means plain text.
func (c *Control) PutArtifact(ctx context.Context, ref AgentRef, conversation, workspace, name, typ string, content io.Reader, record func(Artifact) model.Message) error {
	return c.putArtifact(ctx, ref, conversation, workspace, name, typ, content, func(w *write, a Artifact) error {
		if record == nil {
			return nil
		}
		return w.addTurns(ctx, ref, conversation, record(a))
	})
}

// StoreArtifact is PutArtifact for what is only a part of a tool's result.
func (c *Control) StoreArtifact(ctx context.Context, ref AgentRef, conversation, workspace, name, typ string, content io.Reader) (out Artifact, err error) {
	err = c.putArtifact(ctx, ref, conversation, workspace, name, typ, content, func(_ *write, a Artifact) error {
		out = a
		return nil
	})
	return out, err
}

func (c *Control) putArtifact(ctx context.Context, ref AgentRef, conversation, workspace, name, typ string, content io.Reader, then func(*write, Artifact) error) error {
	name, err := cleanName("an artifact", name)
	if err != nil {
		return err
	}
	if typ == "" {
		typ = "text/plain"
	}
	if _, _, err := mime.ParseMediaType(typ); err != nil || len(typ) > maxName || !strings.Contains(typ, "/") {
		return refuse("InvalidRequest", "%q is not a media type such as text/plain", typ)
	}
	var known *secret.Scrubber
	var sp space
	enter := func(w *write, run Run, t talk) (err error) {
		if err := t.changing(); err != nil {
			return err
		}
		sp, err = c.enter(ctx, w, run, ref, workspace, policy.Artifacts, "write")
		return err
	}
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) (err error) {
		if known, err = w.scrub(ctx, run.Project); err != nil {
			return err
		}
		return enter(w, run, t)
	})
	if err != nil {
		return err
	}
	name, _ = known.Text(name)
	if name, err = cleanName("an artifact", name); err != nil { // it may have become longer
		return err
	}
	if secret, found := known.Find(typ); found {
		return SecretDetected("the type of an artifact", secret)
	}
	store, err := c.blobs()
	if err != nil {
		return err
	}
	hash, size, err := store.Put(known.Reader(content), int64(sp.spec.Files.MaxFileSize))
	if errors.Is(err, blob.ErrTooLarge) {
		return refuse("FileTooLarge", "an artifact may have %s at most", sp.spec.Files.MaxFileSize)
	}
	if errors.Is(err, secret.ErrFound) {
		return refuse("SecretDetected", "the artifact holds %v. Nothing was stored", err)
	}
	if err != nil {
		return err
	}
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := enter(w, run, t); err != nil {
			return err
		}
		if err := w.lockWorkspace(ctx, sp.uid); err != nil {
			return err
		}
		var total int64
		if err := w.QueryRow(ctx, `SELECT coalesce(sum(size), 0)::bigint FROM artifacts WHERE workspace_uid = $1`, sp.uid).Scan(&total); err != nil {
			return err
		}
		if total+size > int64(sp.spec.Files.MaxSize) {
			return refuse("WorkspaceFull", "the artifacts of workspace %s may take %s, and this one would exceed that", sp.name, sp.spec.Files.MaxSize)
		}
		a := Artifact{Workspace: sp.name, Name: name, Type: typ, Size: size, Hash: hash, Author: w.actor.Name, Task: t.task.UID}
		var n int64
		if err := w.QueryRow(ctx, `UPDATE workspaces SET next_artifact = next_artifact + 1 WHERE uid = $1 RETURNING next_artifact - 1`, sp.uid).Scan(&n); err != nil {
			return err
		}
		if err := w.QueryRow(ctx, `INSERT INTO artifacts (workspace_uid, number, scope, run_uid, run, hash, name, type, size, author, task_uid, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now()) RETURNING created_at`,
			sp.uid, n, sp.scope, sp.owner, run.UID, hash, name, typ, size, a.Author, a.Task).Scan(&a.CreatedAt); err != nil {
			return err
		}
		a.ID = idOf("a", n)
		return then(w, a)
	})
}

const selectArtifact = `SELECT number, name, type, size, hash, author, coalesce(task_uid::text, ''), created_at FROM artifacts WHERE workspace_uid = $1 AND scope = $2 `

func (sp space) scanArtifact(row pgx.CollectableRow) (Artifact, error) {
	a := Artifact{Workspace: sp.name}
	var n int64
	err := row.Scan(&n, &a.Name, &a.Type, &a.Size, &a.Hash, &a.Author, &a.Task, &a.CreatedAt)
	a.ID = idOf("a", n)
	return a, err
}

func getArtifact(ctx context.Context, q queryer, sp space, id string) (Artifact, error) {
	missing := refuse("NotFound", "there is no artifact %q in workspace %s", id, sp.name)
	n, ok := numberOf("a", id)
	if !ok {
		return Artifact{}, missing
	}
	rows, err := q.Query(ctx, selectArtifact+`AND number = $3`, sp.uid, sp.scope, n)
	if err != nil {
		return Artifact{}, err
	}
	a, err := pgx.CollectExactlyOneRow(rows, sp.scanArtifact)
	if errors.Is(err, pgx.ErrNoRows) {
		err = missing
	}
	return a, err
}

// artifactExists reports whether a space has an artifact.
func (w *write) artifactExists(ctx context.Context, sp space, id string) (bool, error) {
	_, err := getArtifact(ctx, w, sp, id)
	if Code(err) == "NotFound" {
		return false, nil
	}
	return err == nil, err
}

func (c *Control) GetArtifact(ctx context.Context, ref AgentRef, conversation, workspace, id string) (a Artifact, content io.ReadCloser, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, _ talk) error {
		sp, err := c.enter(ctx, w, run, ref, workspace, policy.Artifacts, "read")
		if err == nil {
			a, err = getArtifact(ctx, w, sp, id)
		}
		return err
	})
	if err != nil {
		return a, nil, err
	}
	content, err = c.openArtifact(a)
	return a, content, err
}

func (c *Control) openArtifact(a Artifact) (io.ReadCloser, error) {
	store, err := c.blobs()
	if err != nil {
		return nil, err
	}
	r, err := store.Get(a.Hash)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, refuse("NotFound", "the content of artifact %s is missing from the blob store", a.ID)
	}
	return r, err
}

// ReadArtifact returns an artifact's text, or some of its lines.
func (c *Control) ReadArtifact(ctx context.Context, ref AgentRef, conversation, workspace, id string, line, lines int) (ArtifactText, error) {
	a, r, err := c.GetArtifact(ctx, ref, conversation, workspace, id)
	if err != nil {
		return ArtifactText{}, err
	}
	defer r.Close()
	t := ArtifactText{Artifact: a, Line: max(line, 1)}
	t.Text, t.Lines, t.More, err = someLines(r, t.Line, lines, maxResult-4<<10)
	if errors.Is(err, errNotText) {
		return ArtifactText{Artifact: a, Note: "This is not text, so its content is not shown."}, nil
	}
	return t, err
}
