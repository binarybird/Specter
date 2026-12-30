// Package client calls the Specter API.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"specter.dev/specter/internal/control"
)

const (
	defaultServer = "http://127.0.0.1:7070"
	attempts      = 4
)

type Client struct {
	Server string
	Token  string
	http   http.Client
	slow   http.Client // for content of any size
}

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
	c := &Client{Server: strings.TrimRight(os.Getenv("SPECTER_SERVER"), "/"), Token: os.Getenv("SPECTER_TOKEN")}
	if c.Server == "" {
		c.Server = local
	}
	// The local server's token must not be sent to another one.
	if c.Token == "" && c.Server == local {
		c.Token = read("token")
	}
	if c.Token == "" {
		return nil, fmt.Errorf("there is no token for %s: set SPECTER_TOKEN, or run this in the folder where `specterd dev` keeps its %s folder", c.Server, Folder)
	}
	c.http.Timeout = time.Minute
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.slow.CheckRedirect = c.http.CheckRedirect
	return c, nil
}

// Bytes is a body that is sent as it is.
type Bytes []byte

// Do makes a call. A change that gets no clear answer is sent again with the
// same key, so that it happens once.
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
	key := uuid.NewString()
	var err error
	for n := range attempts {
		if n > 0 {
			select {
			case <-time.After(200 * time.Millisecond << n):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		var again bool
		if again, err = c.once(ctx, method, path, key, sent, into); !again {
			return err
		}
	}
	return err
}

// Send sends content of any size, once.
func (c *Client) Send(ctx context.Context, path string, content io.Reader, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Server+path, content)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	res, err := c.answer(&c.slow, req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(res.Body).Decode(into)
}

// Fetch writes content of any size.
func (c *Client) Fetch(ctx context.Context, path string, into io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Server+path, nil)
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

// Stream makes a call that is answered in lines, and gives each to line.
func (c *Client) Stream(ctx context.Context, path string, line func(json.RawMessage) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Server+path, nil)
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
			return fmt.Errorf("the answer from %s was cut off: %w", c.Server, err)
		}
		if err := line(v); err != nil {
			return err
		}
	}
}

// answer sends a request, and turns a refusal into an error.
func (c *Client) answer(by *http.Client, req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+c.Token)
	res, err := by.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, fmt.Errorf("Cannot reach Specter at %s. Is `specterd dev` running?", c.Server)
		}
		return nil, fmt.Errorf("no answer from Specter at %s: %w", c.Server, err)
	}
	if res.StatusCode == http.StatusOK {
		return res, nil
	}
	defer res.Body.Close()
	var e control.Error
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&e) != nil || e.Code == "" {
		return nil, fmt.Errorf("%s answered with status %d. Is it Specter?", c.Server, res.StatusCode)
	}
	return nil, &e
}

func (c *Client) once(ctx context.Context, method, path, key string, body []byte, into any) (again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return false, fmt.Errorf("Cannot reach Specter at %s. Is `specterd dev` running?", c.Server)
		}
		return ctx.Err() == nil, fmt.Errorf("no answer from Specter at %s: %w", c.Server, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return ctx.Err() == nil, fmt.Errorf("the answer from %s was cut off: %w", c.Server, err)
	}
	if res.StatusCode != http.StatusOK {
		var e control.Error
		if json.Unmarshal(b, &e) != nil || e.Code == "" {
			return false, fmt.Errorf("%s answered with status %d. Is it Specter?", c.Server, res.StatusCode)
		}
		return e.Retry == "sameKey" || e.Retry == "after", &e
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
