package persistence

import "time"

// Schema-1 wire records are separate from consumer rows. Explicit tags remain
// stable when application fields change; unknown stored fields still refuse.
type authoredNoteEntry struct {
	ID          string    `json:"id"`
	Timestamp   time.Time `json:"timestamp"`
	UpdatedAt   time.Time `json:"updated_at"`
	SessionID   string    `json:"session_id"`
	ClientName  string    `json:"client_name"`
	Body        string    `json:"body"`
	SymbolID    string    `json:"symbol_id"`
	FilePath    string    `json:"file_path"`
	RepoPrefix  string    `json:"repo_prefix"`
	WorkspaceID string    `json:"workspace_id"`
	ProjectID   string    `json:"project_id"`
	Tags        []string  `json:"tags"`
	AutoLinks   []string  `json:"auto_links"`
	Pinned      bool      `json:"pinned"`
}

type authoredMemoryEntry struct {
	ID           string    `json:"id"`
	Timestamp    time.Time `json:"timestamp"`
	UpdatedAt    time.Time `json:"updated_at"`
	LastAccessed time.Time `json:"last_accessed"`
	AccessCount  uint64    `json:"access_count"`
	Body         string    `json:"body"`
	Title        string    `json:"title"`
	Kind         string    `json:"kind"`
	Source       string    `json:"source"`
	Confidence   float32   `json:"confidence"`
	Importance   int       `json:"importance"`
	AuthorAgent  string    `json:"author_agent"`
	SymbolIDs    []string  `json:"symbol_ids"`
	FilePaths    []string  `json:"file_paths"`
	AutoLinks    []string  `json:"auto_links"`
	Tags         []string  `json:"tags"`
	WorkspaceID  string    `json:"workspace_id"`
	ProjectID    string    `json:"project_id"`
	RepoPrefix   string    `json:"repo_prefix"`
	Pinned       bool      `json:"pinned"`
	SupersededBy string    `json:"superseded_by"`
}

type authoredScopeRow struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Repos       []string `json:"repos"`
	Paths       []string `json:"paths"`
}

type authoredNotebookRow struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Tags      []string  `json:"tags"`
	SymbolIDs []string  `json:"symbol_ids"`
	UsedCount uint64    `json:"used_count"`
	LastUsed  time.Time `json:"last_used"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
}

type authoredSuppressionEntry struct {
	IdentityKey string    `json:"identity_key"`
	Rule        string    `json:"rule"`
	Category    string    `json:"category"`
	File        string    `json:"file"`
	SymbolID    string    `json:"symbol_id"`
	Reason      string    `json:"reason"`
	Author      string    `json:"author"`
	HitCount    int64     `json:"hit_count"`
	Created     time.Time `json:"created"`
	LastHit     time.Time `json:"last_hit"`
}

type authoredPromotedToolEntry struct {
	Tool          string    `json:"tool"`
	WorkspaceID   string    `json:"workspace_id"`
	PromotedEpoch int64     `json:"promoted_epoch"`
	LastUsedEpoch int64     `json:"last_used_epoch"`
	UseCount      int64     `json:"use_count"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type authoredSavingsEvent struct {
	TS        time.Time `json:"ts"`
	SessionID string    `json:"session_id"`
	Tool      string    `json:"tool"`
	Repo      string    `json:"repo"`
	Language  string    `json:"language"`
	Model     string    `json:"model"`
	Client    string    `json:"client"`
	Returned  int64     `json:"returned"`
	Saved     int64     `json:"saved"`
}

type authoredSavingsTotalsRow struct {
	Saved    int64 `json:"saved"`
	Returned int64 `json:"returned"`
	Calls    int64 `json:"calls"`
}

type authoredCLIEvent struct {
	TS        time.Time `json:"ts"`
	SessionID string    `json:"session_id"`
	Verb      string    `json:"verb"`
}

type authoredSavingsMeta struct {
	Value int64 `json:"value"`
}
type authoredSequence struct {
	Value int64 `json:"value"`
}

type authoredAccountingDrop struct {
	Checksum string `json:"checksum"`
}
type authoredAccountingEventID struct {
	WriteID string `json:"write_id"`
}
