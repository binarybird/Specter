package api

import (
	"encoding/json"
	"time"
)

// ContactList says whom an agent may message.
type ContactList struct {
	Contacts []Contact `json:"contacts"`
	More     bool      `json:"more,omitempty"` // some were left out
}

type Contact struct {
	Address     string         `json:"address"`
	Description string         `json:"description"`
	Allowed     []Allowed      `json:"allowed"`
	Agents      []ContactAgent `json:"agents,omitempty"`
}

type ContactAgent struct {
	Address string `json:"address"`
	State   string `json:"state"`   // idle, working, paused or failed
	Waiting int    `json:"waiting"` // unread messages
}

// Allowed is a kind of message, and the types that it may have.
type Allowed struct {
	Kind  string   `json:"kind"`
	Types []string `json:"types"`
}

// Decision is an answer, and the rule that gave it.
type Decision struct {
	Allowed bool   `json:"allowed"`
	Rule    string `json:"rule"`
	Rate    string `json:"rate,omitempty"` // how often the rule lets an agent send, such as 30/m
}

// DeadLetter is a message that was accepted and then failed.
type DeadLetter struct {
	Run      string    `json:"run"`
	ID       string    `json:"id"` // as agents see it, such as m12
	From     string    `json:"from"`
	To       string    `json:"to"`
	Kind     string    `json:"kind"`
	Type     string    `json:"type"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	Until    time.Time `json:"until"`              // when it leaves the list
	ClosedBy string    `json:"closedBy,omitempty"` // resent or discarded

	Text string          `json:"text,omitempty"` // left out of lists
	Data json.RawMessage `json:"data,omitempty"`
}

// Resent says what a dead letter was sent again as.
type Resent struct {
	ID    string `json:"id"`
	Agent string `json:"agent"`
}
