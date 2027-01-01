package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Run is a TeamRun with its status.
type Run struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   Metadata        `json:"metadata"`
	Spec       json.RawMessage `json:"spec"`
	Status     RunStatus       `json:"status"`
}

// RunState is what a run is doing, without its parts.
type RunState struct {
	UID         string `json:"uid"`
	Project     string `json:"project"`
	Name        string `json:"name"`
	Snapshot    string `json:"snapshot"`
	Phase       string `json:"phase"` // Running, Succeeded, Failed or Cancelled
	Reason      string `json:"reason,omitempty"`
	Paused      bool   `json:"paused,omitempty"`
	Interactive bool   `json:"interactive,omitempty"` // it may wait for a person
	Budget      Budget `json:"budget"`
	Used        Budget `json:"used"`
}

type RunStatus struct {
	RunState
	Agents []AgentStatus `json:"agents"`
	Tasks  []Task        `json:"tasks"` // in order of creation
	Result *Result       `json:"result,omitempty"`

	Activity    []Activity   `json:"activity,omitempty"`    // in workspaces
	Escalations []Escalation `json:"escalations,omitempty"` // the newest, latest last
}

type AgentStatus struct {
	UID      string `json:"uid"`
	Address  string `json:"address"`
	State    string `json:"state"` // Idle, Pending, Active, Paused, Stopped or Failed
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"` // explains the reason
	Limit    *Limit `json:"limit,omitempty"`   // set when the reason is BudgetExceeded
	Epoch    int64  `json:"epoch"`
	Restarts int    `json:"restarts"`
	Waiting  bool   `json:"waiting,omitempty"` // it is active only because it waits for subtasks
}

type Task struct {
	UID          string          `json:"uid"`
	Name         string          `json:"name"`
	Member       string          `json:"member"`
	Agent        string          `json:"agent,omitempty"`  // its address, once it has one
	Parent       string          `json:"parent,omitempty"` // the name of the task it belongs to
	Phase        string          `json:"phase"`            // Pending, Queued, Running, InReview, Blocked, Succeeded, Failed or Cancelled
	Reason       string          `json:"reason,omitempty"`
	Note         string          `json:"note,omitempty"`  // what is missing, when the reason is AgentBlocked or ToolUnavailable
	Limit        *Limit          `json:"limit,omitempty"` // set when the reason is BudgetExceeded
	Input        Input           `json:"input"`
	DependsOn    []string        `json:"dependsOn,omitempty"`
	ResultSchema json.RawMessage `json:"resultSchema,omitempty"`
	Result       *Result         `json:"result,omitempty"` // under review or rejected, until the task has succeeded
	Review       *Review         `json:"review,omitempty"`
	Round        int             `json:"round,omitempty"` // reviews asked for so far
	Budget       Budget          `json:"budget,omitzero"`
	Deadline     time.Time       `json:"deadline"`
}

// Why is the reason for a task's phase in one line. It may be the agent's words.
func (t Task) Why() string {
	if t.Note != "" {
		return strings.Join(strings.Fields(t.Note), " ")
	}
	return t.Reason
}

type Input struct {
	Text    string          `json:"text,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Results []Outcome       `json:"results,omitempty"` // of the tasks it depends on, once they have ended
}

// Outcome is how a task ended.
type Outcome struct {
	Name   string  `json:"name"`
	Phase  string  `json:"phase"`
	Reason string  `json:"reason,omitempty"`
	Result *Result `json:"result,omitempty"`
}

type Result struct {
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Review says who checks a task's result.
type Review struct {
	By        string `json:"by"`
	MaxRounds int    `json:"maxRounds"`
}

var limitNames = map[string]string{"tokens": "tokens", "cachedTokens": "cached tokens", "turns": "turns"}

// Limit is the budget that a call would exceed.
type Limit struct {
	Level string `json:"level"`          // run, role or task
	Task  string `json:"task,omitempty"` // whose budget it is, if not the caller's own task
	Field string `json:"field"`
	Used  int64  `json:"used"` // activeTime is in milliseconds
	Max   int64  `json:"max"`
}

func (l Limit) String() string {
	if l.Field == "activeTime" {
		return (time.Duration(l.Max) * time.Millisecond).String() + " of active time"
	}
	return fmt.Sprintf("%d %s", l.Max, limitNames[l.Field])
}

// Activity is what an agent has done in a workspace during a run.
type Activity struct {
	Agent         string `json:"agent"`
	Workspace     string `json:"workspace"`
	Commits       int    `json:"commits"`
	Records       int    `json:"records"`
	Confirmations int    `json:"confirmations"` // records of others that it changed last
	Artifacts     int    `json:"artifacts"`
	Claimed       int    `json:"claimed"` // and not finished
	Done          int    `json:"done"`
}

// Escalation is trouble that an agent's supervisor was told about.
type Escalation struct {
	Agent    string    `json:"agent"`
	Told     string    `json:"told,omitempty"` // empty if there was nobody
	Class    string    `json:"class"`          // of the failed messages, or AgentClass
	Code     string    `json:"code"`           // of the last failure
	Failures int       `json:"failures"`
	Paused   bool      `json:"paused,omitempty"`
	At       time.Time `json:"at"`
}

// Transcript is one conversation of an agent.
type Transcript struct {
	UID   string `json:"uid"`
	Kind  string `json:"kind"`
	Task  string `json:"task,omitempty"`
	Open  bool   `json:"open"`
	Turns []Turn `json:"turns"`
}

// Turn is one step of a conversation. Role is user, assistant or tool.
type Turn struct {
	Role        string       `json:"role"`
	Text        string       `json:"text,omitempty"`
	ToolCalls   []ToolCall   `json:"toolCalls,omitempty"`
	ToolResults []ToolResult `json:"toolResults,omitempty"`
	Summary     bool         `json:"summary,omitempty"` // it replaces all turns before it for the model
	Cut         bool         `json:"cut,omitempty"`     // the reply reached its size limit, and so has no tool calls
}

type ToolCall struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Args     string `json:"args"`               // as the model wrote it, so possibly not valid JSON
	Redacted bool   `json:"redacted,omitempty"` // a secret's value in Args was replaced
}

type ToolResult struct {
	CallID string  `json:"callId"`
	Text   string  `json:"text"`
	Error  string  `json:"error,omitempty"` // a stable code, or empty on success
	Images []Image `json:"images,omitempty"`
}

// Image is a picture that a tool returned, without its content.
type Image struct {
	Type string `json:"type"`
	Hash string `json:"hash"`
}

// AgentClass is the Class of an escalation about an agent that broke.
const AgentClass = "agent"

// ContextFull is the Reason of a task whose agent's conversation got too long.
const ContextFull = "ContextFull"
