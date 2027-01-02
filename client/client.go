// Package client calls the API of Specter. It has a method for each operation,
// named as in the OpenAPI file that package api holds.
//
// Errors that Specter answers with are of type *api.Error; api.Code gives their
// code. A change that gets no clear answer is sent again, and happens once.
// A Client may be used by several goroutines at once.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"specter/api"
)

const (
	defaultServer = "http://127.0.0.1:7070"
	attempts      = 6 // over 12 seconds, in which a server can start again
)

type Client struct {
	server string
	token  string
	http   http.Client
	slow   http.Client   // for content of any size
	wait   time.Duration // before the first repetition

	longest time.Duration // between two attempts of a watch
	silence time.Duration // after which a watch's connection counts as lost
}

// New returns a client of a server, such as http://127.0.0.1:7070.
func New(server, token string) *Client {
	c := &Client{server: strings.TrimRight(server, "/"), token: token, wait: 200 * time.Millisecond, longest: 5 * time.Second, silence: 45 * time.Second}
	c.http.Timeout = time.Minute
	// Another address must not get the token.
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.slow.CheckRedirect = c.http.CheckRedirect
	return c
}

// Server is the address that the client calls.
func (c *Client) Server() string { return c.server }

// Folder is what `specterd dev` writes, with the token in it.
const Folder = ".specter"

// FromEnv finds the server and token in SPECTER_SERVER and SPECTER_TOKEN, or
// in the folder that `specterd dev` writes.
func FromEnv() (*Client, error) {
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(Folder, name))
		return strings.TrimSpace(string(b))
	}
	local := read("address")
	if local == "" {
		local = defaultServer
	}
	env := os.Getenv("SPECTER_TOKEN")
	server, token := strings.TrimRight(os.Getenv("SPECTER_SERVER"), "/"), env
	if server == "" {
		server = local
		// The folder may have come with somebody's files, and say anything.
		if u, err := url.Parse(local); env != "" && (err != nil || u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback()) {
			return nil, fmt.Errorf("the %s folder here names the server %s, which is not on this machine. To send it the token in SPECTER_TOKEN, set SPECTER_SERVER too", Folder, local)
		}
	}
	// The local server's token must not be sent to another one.
	if token == "" && server == local {
		token = read("token")
	}
	if token == "" {
		return nil, fmt.Errorf("there is no token for %s: set SPECTER_TOKEN, or run this in the folder where `specterd dev` keeps its %s folder", server, Folder)
	}
	return New(server, token), nil
}

// Bytes is a body that is sent as it is.
type Bytes []byte

// Do makes a call that this package has no method for. A change that gets no
// clear answer is sent again with the same key, so that it happens once. The
// body is sent as JSON, unless it is Bytes. into may be a *[]byte.
func (c *Client) Do(ctx context.Context, method, path string, body, into any) error {
	var sent []byte
	if b, ok := body.(Bytes); ok {
		sent = b
	} else if body != nil {
		var err error
		if sent, err = json.Marshal(body); err != nil {
			return err
		}
	}
	key := rand.Text()
	var err error
	arrived := false // whether any attempt may have reached the server
	for n := range attempts {
		if n > 0 {
			select {
			case <-time.After(c.wait << n):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var again bool
		again, err = c.once(ctx, method, path, key, sent, into)
		if errors.As(err, new(unreachable)) {
			again = arrived
		} else {
			arrived = true
		}
		if !again {
			return err
		}
	}
	if api.Code(err) == "" && method != http.MethodGet {
		return fmt.Errorf("%w. It is not known whether the change was made", err)
	}
	return err
}

// unreachable is the error of a request that was not sent.
type unreachable struct{ server string }

func (u unreachable) Error() string {
	return "Cannot reach Specter at " + u.server + ". Is `specterd dev` running?"
}

// send sends content of any size, once.
func (c *Client) send(ctx context.Context, path, key string, content io.Reader, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server+path, content)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.answer(&c.slow, req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(res.Body).Decode(into)
}

// fetch writes content of any size.
func (c *Client) fetch(ctx context.Context, path string, into io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.server+path, nil)
	if err != nil {
		return err
	}
	res, err := c.answer(&c.slow, req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, err = io.Copy(into, res.Body)
	return err
}

// stream makes a call that is answered in lines, and gives each to line.
func (c *Client) stream(ctx context.Context, method, path string, line func(json.RawMessage) error) error {
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, nil)
	if err != nil {
		return err
	}
	res, err := c.answer(&c.slow, req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	for d := json.NewDecoder(res.Body); ; {
		var v json.RawMessage
		if err := d.Decode(&v); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("the answer from %s was cut off: %w", c.server, err)
		}
		if err := line(v); err != nil {
			return err
		}
	}
}

// answer sends a request, and turns a refusal into an error.
func (c *Client) answer(by *http.Client, req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	if req.Method != http.MethodGet && req.Header.Get("Idempotency-Key") == "" {
		req.Header.Set("Idempotency-Key", rand.Text())
	}
	res, err := by.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, unreachable{c.server}
		}
		return nil, fmt.Errorf("no answer from Specter at %s: %w", c.server, err)
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer res.Body.Close()
	var e api.Error
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&e) != nil || e.Code == "" {
		return nil, fmt.Errorf("%s answered with status %d. Is it Specter?", c.server, res.StatusCode)
	}
	return nil, &e
}

func (c *Client) once(ctx context.Context, method, path, key string, body []byte, into any) (again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return false, unreachable{c.server}
		}
		return ctx.Err() == nil, fmt.Errorf("no answer from Specter at %s: %w", c.server, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return ctx.Err() == nil, fmt.Errorf("the answer from %s was cut off: %w", c.server, err)
	}
	if res.StatusCode != http.StatusOK {
		var e api.Error
		if json.Unmarshal(b, &e) != nil || e.Code == "" {
			return false, fmt.Errorf("%s answered with status %d. Is it Specter?", c.server, res.StatusCode)
		}
		return e.Retry == api.RetrySameKey || e.Retry == api.RetryAfter, &e
	}
	if raw, ok := into.(*[]byte); ok {
		*raw = b
		return false, nil
	}
	if into == nil {
		return false, nil
	}
	return false, json.Unmarshal(b, into)
}
