package api

import "time"

// AuditEntry is what somebody did or tried. The hash covers all other fields.
type AuditEntry struct {
	Schema        string         `json:"schema"`
	ID            string         `json:"id"`
	Stream        string         `json:"stream"`
	Sequence      int64          `json:"sequence"`
	Time          time.Time      `json:"time"`
	Actor         Actor          `json:"actor"`
	Action        string         `json:"action"`
	Outcome       string         `json:"outcome"`
	Target        Target         `json:"target"`
	Context       AuditContext   `json:"context,omitzero"`
	Operation     string         `json:"operation"`
	Configuration string         `json:"configuration,omitempty"`
	Reason        *Reason        `json:"reason,omitempty"`
	Details       map[string]any `json:"details,omitempty"`
	Hash          string         `json:"hash,omitempty"`
}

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

type AuditContext struct {
	Request  string `json:"request,omitempty"`
	Run      string `json:"run,omitempty"`
	Task     string `json:"task,omitempty"`
	ToolCall string `json:"toolCall,omitempty"`
}

type Reason struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}
