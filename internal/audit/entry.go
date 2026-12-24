// Package audit writes and reads the append-only audit log.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gowebpki/jcs"
)

const (
	Schema     = "specter.audit/v1alpha1"
	Cluster    = "cluster" // the stream for entries outside any project
	maxDetails = 64 << 10
)

type Actor struct {
	Kind  string `json:"kind"` // user, agent, host or system
	ID    string `json:"id,omitempty"`
	Name  string `json:"name"`
	Host  string `json:"host,omitempty"`
	Epoch int64  `json:"epoch,omitempty"`
}

type Target struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type Context struct {
	Request  string `json:"request,omitempty"`
	Run      string `json:"run,omitempty"`
	Task     string `json:"task,omitempty"`
	ToolCall string `json:"toolCall,omitempty"`
}

type Reason struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

type Entry struct {
	Schema        string         `json:"schema"`
	ID            string         `json:"id"`
	Stream        string         `json:"stream"`
	Sequence      int64          `json:"sequence"`
	Time          time.Time      `json:"time"`
	Actor         Actor          `json:"actor"`
	Action        string         `json:"action"`
	Outcome       string         `json:"outcome"`
	Target        Target         `json:"target"`
	Context       Context        `json:"context,omitzero"`
	Operation     string         `json:"operation"`
	Configuration string         `json:"configuration,omitempty"`
	Reason        *Reason        `json:"reason,omitempty"`
	Details       map[string]any `json:"details,omitempty"`
	Hash          string         `json:"hash,omitempty"`
}

func canonical(e Entry) ([]byte, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return jcs.Transform(b)
}

// ComputeHash is the SHA-256 of the canonical entry without its hash.
func ComputeHash(e Entry) (string, error) {
	e.Hash = ""
	b, err := canonical(e)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func (e Entry) check() error {
	spec, ok := Actions[e.Action]
	switch {
	case !ok:
		return fmt.Errorf("audit: unknown action %q", e.Action)
	case !outcomes[e.Outcome]:
		return fmt.Errorf("audit: unknown outcome %q", e.Outcome)
	case e.Stream == "" || e.Operation == "" || e.Actor.Kind == "" || e.Actor.Name == "" || e.Target.ID == "":
		return errors.New("audit: stream, operation, actor and target are required")
	}
	for k := range e.Details {
		if !slices.Contains(spec.Details, k) {
			return fmt.Errorf("audit: %s may not record %q", e.Action, k)
		}
	}
	if b, err := json.Marshal(e.Details); err != nil {
		return err
	} else if len(b) > maxDetails {
		return fmt.Errorf("audit: details of %s are over 64 KiB", e.Action)
	}
	return nil
}
