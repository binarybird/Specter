package api

import (
	"encoding/json"
	"time"
)

// Object is a stored object. What Spec and Status hold depends on Kind.
type Object struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   Metadata        `json:"metadata"`
	Spec       json.RawMessage `json:"spec"`
	Status     json.RawMessage `json:"status,omitempty"`
}

type Metadata struct {
	Name      string            `json:"name"`
	Project   string            `json:"project"`
	Labels    map[string]string `json:"labels,omitempty"`
	UID       string            `json:"uid"`
	Revision  int64             `json:"revision"`
	CreatedAt time.Time         `json:"createdAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
}

// Change says what applying a definition did to an object.
type Change struct {
	Key      Key    `json:"key"`
	Action   string `json:"action"` // created, updated or unchanged
	Revision int64  `json:"revision"`
}
