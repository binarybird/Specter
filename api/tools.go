package api

// ToolState describes a tool of a server for people.
type ToolState struct {
	Name        string `json:"name"`
	Effect      string `json:"effect"`
	State       string `json:"state"` // Accepted, Changed or NotSeen
	Description string `json:"description,omitempty"`
	Waiting     string `json:"waiting,omitempty"` // the description that waits to be accepted
	Schema      any    `json:"schema,omitempty"`
	NewSchema   any    `json:"newSchema,omitempty"` // that waits to be accepted
	Hash        string `json:"hash,omitempty"`      // of what waits to be accepted
}

// Progress is one line of an answer that takes a while. The last has Tools or
// Error.
type Progress struct {
	Step  string      `json:"step,omitempty"`
	Tools []FoundTool `json:"tools,omitempty"`
	Error string      `json:"error,omitempty"`
}

// FoundTool is a tool that a server offers.
type FoundTool struct {
	Name        string `json:"name"`
	Effect      string `json:"effect"`
	Description string `json:"description"`
}
