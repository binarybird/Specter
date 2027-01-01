// Package audit writes and reads the append-only audit log.
package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"specter/api"

	"github.com/gowebpki/jcs"
)

const (
	Schema     = "specter.audit/v1alpha1"
	Cluster    = "cluster" // the stream for entries outside any project
	maxDetails = 64 << 10
)

type (
	Entry   = api.AuditEntry
	Actor   = api.Actor
	Target  = api.Target
	Context = api.AuditContext
	Reason  = api.Reason
)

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

func check(e Entry) error {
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
