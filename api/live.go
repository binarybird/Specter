package api

import "time"

// ProjectSummary is what goes on in a project.
type ProjectSummary struct {
	Name         string         `json:"name"`
	Runs         map[string]int `json:"runs"` // by phase
	ActiveAgents int            `json:"activeAgents"`
	Used         Budget         `json:"used"` // by all runs, also deleted ones
}

// RunSummary is a run in a list, with its parts counted.
type RunSummary struct {
	UID         string      `json:"uid"`
	Project     string      `json:"project"`
	Name        string      `json:"name"`
	Team        string      `json:"team"`
	Phase       string      `json:"phase"` // as in RunState
	Reason      string      `json:"reason,omitempty"`
	Paused      bool        `json:"paused,omitempty"`
	Interactive bool        `json:"interactive,omitempty"`
	CreatedAt   time.Time   `json:"createdAt"`
	EndedAt     *time.Time  `json:"endedAt,omitempty"`
	Budget      Budget      `json:"budget"`
	Used        Budget      `json:"used"`
	Tasks       TaskCounts  `json:"tasks"`
	Agents      AgentCounts `json:"agents"`
}

type TaskCounts struct {
	Total   int `json:"total"`
	Ended   int `json:"ended"`  // in any way
	Failed  int `json:"failed"` // also part of Ended
	Blocked int `json:"blocked"`
}

type AgentCounts struct {
	Total  int `json:"total"`
	Active int `json:"active"` // working, waiting for others, or about to start
	Paused int `json:"paused"`
	Failed int `json:"failed"`
}

// AgentSummary is an agent in a list of all agents.
type AgentSummary struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Address string `json:"address"`
	State   string `json:"state"` // as in AgentStatus
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Waiting bool   `json:"waiting,omitempty"`
	Task    string `json:"task,omitempty"` // what it works on, or reviews
}

// Types of the events of a watch. A watch is an answer that goes on, with one
// event a line. It tells how things are, not each step on the way, and may tell
// something again that the reader knows.
const (
	EventReset    = "reset"    // forget what was told before: everything there is follows
	EventChanged  = "changed"  // something is new, or has changed
	EventDeleted  = "deleted"  // something is gone
	EventBookmark = "bookmark" // all is told up to here, and a later watch may go on from Position
)

// Event is a line of WatchAll.
type Event struct {
	Type     string      `json:"type"`
	Position string      `json:"position,omitempty"` // of a bookmark
	Object   *ObjectRef  `json:"object,omitempty"`   // what changed or is gone
	Run      *RunSummary `json:"run,omitempty"`      // if a run changed
}

// ObjectRef names one revision of an object.
type ObjectRef struct {
	UID      string `json:"uid"`
	Project  string `json:"project"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Revision int64  `json:"revision,omitempty"`
}

// RunEvent is a line of WatchRun.
type RunEvent struct {
	Type     string `json:"type"`
	Position string `json:"position,omitempty"` // of a bookmark
	Run      *Run   `json:"run,omitempty"`      // as it is now, if it changed
}

// TurnEvent is a line of WatchTranscript. A turn with the number of an earlier
// one of its conversation takes that one's place.
type TurnEvent struct {
	Type         string `json:"type"`
	Position     string `json:"position,omitempty"`     // of a bookmark
	Conversation string `json:"conversation,omitempty"` // its UID
	Kind         string `json:"kind,omitempty"`         // task, review or general
	Task         string `json:"task,omitempty"`
	Number       int64  `json:"number,omitempty"` // in the conversation
	Turn         *Turn  `json:"turn,omitempty"`
}
