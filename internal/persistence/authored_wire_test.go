//go:build darwin || linux

package persistence

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestAuthoredSchemaGoldenRecords(t *testing.T) {
	cases := []struct {
		kind              AuthoredKind
		repo, id, payload string
	}{
		{AuthoredNotes, "repo", "n", `{"id":"n","timestamp":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:06Z","session_id":"s","client_name":"c","body":"b","symbol_id":"symbol","file_path":"a.go","repo_prefix":"prefix","workspace_id":"w","project_id":"p","tags":["tag"],"auto_links":["link"],"pinned":true}`},
		{AuthoredMemories, "repo", "m", `{"id":"m","timestamp":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:06Z","last_accessed":"2026-01-02T03:04:07Z","access_count":9,"body":"body","title":"title","kind":"decision","source":"manual","confidence":0.75,"importance":5,"author_agent":"agent","symbol_ids":["symbol"],"file_paths":["a.go"],"auto_links":["link"],"tags":["tag"],"workspace_id":"w","project_id":"p","repo_prefix":"prefix","pinned":true,"superseded_by":"next"}`},
		{AuthoredScopes, "", "scope", `{"name":"scope","description":"desc","repos":["repo"],"paths":["src"]}`},
		{AuthoredNotebooks, "repo", "book", `{"id":"book","title":"title","body":"body","tags":["tag"],"symbol_ids":["symbol"],"used_count":7,"last_used":"2026-01-02T03:04:05Z","created":"2026-01-02T03:04:06Z","updated":"2026-01-02T03:04:07Z"}`},
		{AuthoredSuppressions, "repo", "key", `{"identity_key":"key","rule":"rule","category":"category","file":"a.go","symbol_id":"symbol","reason":"reason","author":"author","hit_count":4,"created":"2026-01-02T03:04:05Z","last_hit":"2026-01-02T03:04:06Z"}`},
		{AuthoredPromotedTools, "repo", "tool", `{"tool":"tool","workspace_id":"w","promoted_epoch":3,"last_used_epoch":4,"use_count":5,"updated_at":"2026-01-02T03:04:05Z"}`},
		{AuthoredToolSurfaceMeta, "repo", "", `{"session_epoch":3}`},
		{AuthoredSavingsEvents, "", "1", `{"ts":"2026-01-02T03:04:05Z","session_id":"s","tool":"tool","repo":"repo","language":"go","model":"model","client":"client","returned":2,"saved":3}`},
		{AuthoredSavingsTotals, "", "repo:r", `{"saved":7,"returned":9,"calls":2}`},
		{AuthoredSavingsMeta, "", "first_seen", `{"value":9}`},
		{AuthoredCLIEvents, "", "2", `{"ts":"2026-01-02T03:04:05Z","session_id":"s","verb":"query"}`},
		{AuthoredMigrationMarks, "global", "scopes", `{"done_at":7}`},
		{AuthoredSequences, "", "cli_events", `{"value":12}`},
	}
	for _, test := range cases {
		t.Run(string(test.kind), func(t *testing.T) {
			record := AuthoredRecord{Kind: test.kind, RepoKey: test.repo, ID: test.id, Revision: 1, Data: json.RawMessage(test.payload)}
			normalized, err := normalizeAuthoredRecord(record)
			require.NoError(t, err)
			require.JSONEq(t, test.payload, string(normalized.Data))
			record.Data = json.RawMessage(strings.TrimSuffix(test.payload, "}") + `,"future":1}`)
			_, err = normalizeAuthoredRecord(record)
			require.ErrorIs(t, err, ErrAuthoredInvalid)
		})
	}
}
