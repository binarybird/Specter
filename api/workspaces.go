package api

import (
	"encoding/json"
	"time"
)

// File is a file of a workspace.
type File struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Size     int64  `json:"size"`
}

// Commit is a change to the files of a workspace.
type Commit struct {
	Commit  string    `json:"commit"`
	Author  string    `json:"author"`
	Task    string    `json:"task,omitempty"`
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

type Diff struct {
	Text string `json:"text"`
	More bool   `json:"more"` // it was cut off
}

// Record is a record of a collection, with who made and changed it.
type Record struct {
	ID        string          `json:"id"` // such as r12, within its workspace
	Revision  int             `json:"revision"`
	Author    string          `json:"author"`
	Editor    string          `json:"editor"` // who changed it last
	Task      string          `json:"task,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
	Data      json.RawMessage `json:"data"`
}

// Artifact is a file that never changes.
type Artifact struct {
	ID        string    `json:"id"` // such as a7, within its workspace
	Workspace string    `json:"workspace"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Size      int64     `json:"size"`
	Hash      string    `json:"hash"`
	Author    string    `json:"author"`
	Task      string    `json:"task,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// WorkItem is a piece of work that a task has claimed or finished.
type WorkItem struct {
	Name      string     `json:"name"`
	State     string     `json:"state"` // claimed or done
	Holder    string     `json:"holder"`
	Task      string     `json:"task,omitempty"`
	Result    string     `json:"result,omitempty"`
	ClaimedAt time.Time  `json:"claimedAt"`
	DoneAt    *time.Time `json:"doneAt,omitempty"`
	Yours     bool       `json:"yours,omitempty"` // claimed by the task that asks
}

// Usage is the size of each part of a workspace, for all runs together.
type Usage struct {
	Files         int64 `json:"files"` // bytes on disk, with all history
	MaxFiles      Size  `json:"maxFiles"`
	Commits       int64 `json:"commits"`
	Branches      int64 `json:"branches"`
	Records       int64 `json:"records"`
	RecordBytes   int64 `json:"recordBytes"`
	Artifacts     int64 `json:"artifacts"`
	ArtifactBytes int64 `json:"artifactBytes"`
	Claimed       int64 `json:"claimed"`
	Done          int64 `json:"done"`
}

// Pushed says what a push changed on main. Without changes, From is To.
type Pushed struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Files   int    `json:"files"` // that were sent
	Added   int    `json:"added"`
	Changed int    `json:"changed"`
	Deleted int    `json:"deleted"`
}
