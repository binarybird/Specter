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
