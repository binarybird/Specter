// Package server is the HTTP API, and the development server that runs
// everything in one process.
package server

import (
	"specter/api"

	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"specter/internal/audit"
	"specter/internal/control"
	"specter/internal/host"
)

var admin = audit.Actor{Kind: "user", ID: "admin", Name: "admin"}

type server struct {
	control *control.Control
	token   [32]byte
	wake    func()
	log     *slog.Logger
	starter host.Starter

	mu         sync.Mutex
	lastFailed time.Time

	watches watches
}

// API is the HTTP API.
type API struct {
	http.Handler
	server *server
}

// EndWatches ends the answers that would go on for ever, when the server stops.
func (a *API) EndWatches() { a.server.watches.end() }

// New returns the API. Calls need the token. wake is called after each change,
// so that new work starts at once.
// starter runs the tool servers that people try; nil if there is none.
func New(c *control.Control, token string, wake func(), log *slog.Logger, starter host.Starter) *API {
	s := &server{control: c, token: sha256.Sum256([]byte(token)), wake: wake, log: log, starter: starter, watches: newWatches()}
	mux := http.NewServeMux()
	for _, r := range routes {
		mux.HandleFunc(r.pattern, func(w http.ResponseWriter, req *http.Request) { s.serve(w, req, r) })
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		fail(w, requestID(req), noSuchOperation())
	})
	return &API{s.guard(mux), s}
}

type idKey struct{}

func requestID(r *http.Request) string { return r.Context().Value(idKey{}).(string) }

// guard authenticates before anything else looks at the request.
func (s *server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 6)
		rand.Read(b)
		id := "req-" + hex.EncodeToString(b)
		// There is no web page that uses this API, so a browser's request comes from elsewhere.
		if r.Header.Get("Origin") != "" {
			fail(w, id, &control.Error{Code: "Forbidden", Message: "requests from web pages are not accepted", Retry: "no"})
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(sum[:], s.token[:]) != 1 {
			s.failedLogin(r.Context(), id)
			fail(w, id, &control.Error{Code: "Unauthenticated", Message: "a valid token is needed", Retry: "no"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), idKey{}, id)))
	})
}

// failedLogin records at most one failure a minute, so that nobody can fill the
// audit log without a token.
func (s *server) failedLogin(ctx context.Context, id string) {
	s.mu.Lock()
	due := time.Since(s.lastFailed) > time.Minute
	if due {
		s.lastFailed = time.Now()
	}
	s.mu.Unlock()
	if due {
		s.control.RecordAccess(ctx, control.Caller{Actor: audit.Actor{Kind: "user", Name: "unknown"}, RequestID: id}, "auth.failed")
	}
}

func (s *server) serve(w http.ResponseWriter, r *http.Request, rt route) {
	id := requestID(r)
	c := &call{r, s.control, control.Caller{Actor: admin, OperationKey: r.Header.Get("Idempotency-Key"), RequestID: id}, s.starter, s}
	var out any
	var err error
	if r.Method != http.MethodGet && c.by.OperationKey == "" {
		err = invalid("a change needs an Idempotency-Key")
	} else {
		out, err = rt.run(r.Context(), c)
	}
	if err != nil {
		var known *control.Error
		if !errors.As(err, &known) && r.Context().Err() == nil {
			s.log.Error("request failed", "request", id, "method", r.Method, "path", r.URL.Path, "error", err)
		}
		fail(w, id, err)
		return
	}
	if r.Method != http.MethodGet {
		s.wake()
	}
	if f, ok := out.(interface{ send(http.ResponseWriter) }); ok {
		f.send(w)
		return
	}
	write(w, http.StatusOK, out)
}

var statuses = map[string]int{
	"InvalidRequest": 400, "Unauthenticated": 401, "Forbidden": 403, "NotFound": 404,
	"InvalidPath": 400, "FileTooLarge": 413, "WorkspaceFull": 413, "HasData": 409, "MergeConflict": 409, "Conflict": 409,
	"StillReferenced": 409, "SecretTooShort": 400, "SecretDetected": 400, "SecretTooLarge": 400, "IdempotencyConflict": 409, "RevisionConflict": 412,
	"UnknownRecipient": 404, "RecipientFailed": 409, "InboxFull": 409, "LoopLimit": 409, "Denied": 403,
	"SecretNotSet": 409, "SecretNotAllowed": 403, "SecretInvalid": 409, "ValidationFailed": 422, "AuditUnavailable": 503, "Unavailable": 503,
	"RevisionExpired": 410, "RateLimited": 429,
}

func fail(w http.ResponseWriter, id string, err error) {
	var e *control.Error
	if !errors.As(err, &e) {
		// The cause may name internal details, so it is not sent.
		e = &control.Error{Code: "Unavailable", Message: "the request could not be completed; its outcome is unknown", Retry: "sameKey"}
	}
	answer := *e
	if answer.Request = id; answer.Fields == nil {
		answer.Fields = []api.Problem{}
	}
	status := statuses[e.Code]
	if status == 0 {
		status = http.StatusInternalServerError
	}
	write(w, status, answer)
}

// raw is an answer that is not JSON: the bytes of a file.
type raw struct {
	io.ReadCloser
	size int64
}

func (f raw) send(w http.ResponseWriter) {
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.FormatInt(f.size, 10)) // so that the caller notices if it is cut off
	if _, err := io.Copy(w, f); err != nil {
		panic(http.ErrAbortHandler)
	}
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
