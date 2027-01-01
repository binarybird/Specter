package api

import "encoding/json"

// Definition is an object as somebody writes it. What Spec holds depends on Kind.
type Definition struct {
	APIVersion string             `json:"apiVersion"`
	Kind       string             `json:"kind"`
	Metadata   DefinitionMetadata `json:"metadata"`
	Spec       json.RawMessage    `json:"spec"`
}

type DefinitionMetadata struct {
	Name    string            `json:"name"`
	Project string            `json:"project,omitempty"` // default, if left out
	Labels  map[string]string `json:"labels,omitempty"`
}

// ApplyRequest creates or updates objects, all or none.
type ApplyRequest struct {
	Objects    []Definition `json:"objects"`
	DryRun     bool         `json:"dryRun,omitempty"`     // check, and change nothing
	IfRevision int64        `json:"ifRevision,omitempty"` // refuse if an object is at another revision
}

type ApplyAnswer struct {
	Changes []Change `json:"changes"`
}

// ResumeRequest gives a blocked task what it was missing.
type ResumeRequest struct {
	Text string `json:"text"`
}

// MessageRequest is what the operator says to an agent.
type MessageRequest struct {
	Text string `json:"text"`
}

// Sent says where a message of the operator went.
type Sent struct {
	ID   string `json:"id"`             // such as m12
	Task string `json:"task,omitempty"` // whose conversation has it; empty for the agent's general one
}

type ResendRequest struct {
	Deadline string `json:"deadline,omitempty"` // such as 30m; default: that of the message's kind
}

// AcceptRequest accepts what a server says about its tools.
type AcceptRequest struct {
	Tools  map[string]string `json:"tools"` // the hash of each tool, as listed
	DryRun bool              `json:"dryRun,omitempty"`
}
