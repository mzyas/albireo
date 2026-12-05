// Package server implements Albiagent's loopback-only HTTP/SSE panel server,
// multi-session SessionManager, and read-only git/workspace views matching @albiagent/server.
package server

import "github.com/mzyas/albiagent/runtime/internal/types"

// ChangeStatus classifies git working-tree and index status entries.
type ChangeStatus string

const (
	StatusModified   ChangeStatus = "modified"
	StatusAdded      ChangeStatus = "added"
	StatusDeleted    ChangeStatus = "deleted"
	StatusRenamed    ChangeStatus = "renamed"
	StatusUntracked  ChangeStatus = "untracked"
	StatusConflicted ChangeStatus = "conflicted"
)

// ChangedFile describes one changed file entry relative to the session workspace root.
type ChangedFile struct {
	Path     string       `json:"path"`
	From     string       `json:"from,omitempty"`
	Status   ChangeStatus `json:"status"`
	Staged   bool         `json:"staged"`
	Unstaged bool         `json:"unstaged"`
}

// Changes is the response payload of GET /workspace/changes.
type Changes struct {
	Git       bool          `json:"git"`
	Reason    string        `json:"reason,omitempty"` // "no-git" | "no-repo"
	Branch    string        `json:"branch,omitempty"`
	Detached  *bool         `json:"detached,omitempty"`
	Files     []ChangedFile `json:"files"`
	Truncated bool          `json:"truncated"`
}

// FileDiff is the response payload of GET /workspace/diff.
type FileDiff struct {
	Path      string `json:"path"`
	Diff      string `json:"diff"`
	Truncated bool   `json:"truncated"`
}

// FileList is the response payload of GET /workspace/files.
type FileList struct {
	Files []string `json:"files"`
	Total int      `json:"total"`
}

// FilePreview is the response payload of GET /workspace/file.
type FilePreview struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Binary    bool   `json:"binary"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated"`
}

// SessionSummary describes one live or disk-persisted session in GET /sessions.
type SessionSummary struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Cwd          string `json:"cwd"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
	MessageCount int    `json:"messageCount"`
	Live         bool   `json:"live"`
	Status       string `json:"status"` // "idle" | "running"
	Pending      int    `json:"pending"`
}

// SessionsResponse is the response payload of GET /sessions.
type SessionsResponse struct {
	Sessions   []SessionSummary `json:"sessions"`
	Workspaces []string         `json:"workspaces"`
	Primary    *string          `json:"primary"`
	CanCreate  bool             `json:"canCreate"`
	Cwd        string           `json:"cwd"`
}

// CheckpointsResponse is the response payload of GET /checkpoints.
type CheckpointsResponse struct {
	HeadID      *string                `json:"headId"`
	Checkpoints []types.CheckpointInfo `json:"checkpoints"`
}

// TasksResponse is the response payload of GET /tasks.
type TasksResponse struct {
	Tasks []types.BackgroundTaskState `json:"tasks"`
}
