// Package control holds every durable operation. Hosts and the API use it;
// nothing else touches the database.
package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/blob"
	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

type Control struct {
	Log *slog.Logger // for trouble that no caller can act on

	db    *pgxpool.Pool
	data  string
	blobs func() (*blob.Store, error)
	turns turnstile // for changes to files

	master    *secret.Master // set by Open
	scrubbers scrubbers

	shrunk sync.Map // workspaces with branches that went since Retain last looked

	mu      sync.Mutex
	changed chan struct{}
}

// New uses a database, and a folder for what is kept outside it: the
// repositories of workspaces, and artifacts.
func New(db *pgxpool.Pool, data string) *Control {
	return &Control{Log: slog.New(slog.DiscardHandler), db: db, data: data, changed: make(chan struct{}), turns: newTurnstile(),
		blobs: sync.OnceValues(func() (*blob.Store, error) { return blob.Open(filepath.Join(data, "blobs")) })}
}

// Changed returns a channel that is closed at the next change that may give
// someone work. It only says that it is time to look: get a new one first, then look.
func (c *Control) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

func (c *Control) signal() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.changed)
	c.changed = make(chan struct{})
}

// transact runs one transaction, and signals its changes once they are committed.
func (c *Control) transact(ctx context.Context, w *write, fn func() error) error {
	w.c = c
	err := pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		w.Tx = tx
		if err := fn(); err != nil {
			return err
		}
		return w.settleFailures(ctx)
	})
	if err == nil {
		for _, project := range w.secrets { // so that the log knows them too
			if _, err := c.scrubber(context.WithoutCancel(ctx), c.db, project, true); err != nil {
				c.Log.Error("cannot prepare the known values for the log", "project", project, "error", err)
			}
		}
	}
	if err == nil && w.changed {
		c.signal()
	}
	return err
}

// Error is a refusal with a stable code.
type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Retry   string         `json:"retry"` // no, sameKey or after
	Fields  []spec.Problem `json:"fields"`

	blameless bool // which the caller could not know, so it is no failure of its own
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func refuse(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Retry: "no", Fields: []spec.Problem{}}
}

// Code returns the stable code of an error, or "" if it has none.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func wrap(err error) error {
	if errors.Is(err, audit.ErrUnavailable) {
		return &Error{Code: "AuditUnavailable", Message: "the audit log cannot be written, so nothing was changed",
			Retry: "after", Fields: []spec.Problem{}}
	}
	return err
}

// Caller is who asked, as established by the server and never by a model.
type Caller struct {
	Actor        audit.Actor
	OperationKey string
	RequestID    string
}

// write is one transaction, with what its audit entries share.
type write struct {
	pgx.Tx
	c         *Control
	actor     audit.Actor
	operation string
	request   string
	changed   bool // someone may have work now

	project   string   // of the agent that acts
	secrets   []string // projects whose secrets this changes
	scrubbers map[string]*secret.Scrubber
	failures  []failure // of messages, for settleFailures
}

func (w *write) audit(ctx context.Context, e audit.Entry) error {
	e.Actor, e.Operation, e.Context.Request = w.actor, w.operation, w.request
	if err := w.scrubEntry(ctx, &e); err != nil {
		return err
	}
	_, err := audit.Append(ctx, w.Tx, e)
	return err
}

var errDryRun = errors.New("dry run")

// change runs a user's operation once for each key. A repeat with the same
// request returns the first outcome.
func change[T any](ctx context.Context, c *Control, by Caller, name string, request any, dryRun bool, fn func(*write) (T, error)) (T, error) {
	var out T
	if by.OperationKey == "" {
		return out, refuse("InvalidRequest", "a change needs an Idempotency-Key")
	}
	b, err := json.Marshal([]any{name, request})
	if err != nil {
		return out, err
	}
	sum := sha256.Sum256(b)
	hash := hex.EncodeToString(sum[:])
	if c.master != nil {
		hash = c.master.Tag(b) // a plain hash would let others guess what a request held
	}
	w := &write{actor: by.Actor, operation: uuid.NewString(), request: by.RequestID}
	err = c.transact(ctx, w, func() error {
		// A second request with this key waits here until the first ends.
		tag, err := w.Exec(ctx, `INSERT INTO operations (caller, key, request_hash, created_at) VALUES ($1, $2, $3, now())
			ON CONFLICT DO NOTHING`, by.Actor.ID, by.OperationKey, hash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var before string
			var response []byte
			if err := w.QueryRow(ctx, `SELECT request_hash, response FROM operations WHERE caller = $1 AND key = $2`,
				by.Actor.ID, by.OperationKey).Scan(&before, &response); err != nil {
				return err
			}
			if before != hash {
				return refuse("IdempotencyConflict", "this Idempotency-Key was used for a different request")
			}
			return json.Unmarshal(response, &out)
		}
		if out, err = fn(w); err != nil {
			return err
		}
		if dryRun {
			return errDryRun
		}
		response, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = w.Exec(ctx, `UPDATE operations SET response = $3 WHERE caller = $1 AND key = $2`, by.Actor.ID, by.OperationKey, response)
		return err
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	return out, wrap(err)
}

const operationsKept = 7 * 24 * time.Hour

// lockProject makes changes to one project's objects run one at a time, so that
// references stay valid.
func lockProject(ctx context.Context, tx pgx.Tx, project string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('objects:' || $1, 0))`, project)
	return err
}
