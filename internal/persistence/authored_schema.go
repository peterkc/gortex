package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// AuthoredKind names a record family in the authored schema, independently of
// graph generations. The values retain the sidecar's table identities.
type AuthoredKind string

const (
	AuthoredNotes              AuthoredKind = "notes"
	AuthoredMemories           AuthoredKind = "memories"
	AuthoredScopes             AuthoredKind = "scopes"
	AuthoredNotebooks          AuthoredKind = "notebooks"
	AuthoredSuppressions       AuthoredKind = "suppressions"
	AuthoredPromotedTools      AuthoredKind = "promoted_tools"
	AuthoredToolSurfaceMeta    AuthoredKind = "tool_surface_meta"
	AuthoredSavingsEvents      AuthoredKind = "savings_events"
	AuthoredSavingsTotals      AuthoredKind = "savings_totals"
	AuthoredSavingsMeta        AuthoredKind = "savings_meta"
	AuthoredCLIEvents          AuthoredKind = "cli_events"
	AuthoredMigrationMarks     AuthoredKind = "migration_marks"
	AuthoredSequences          AuthoredKind = "sequences"
	AuthoredAccountingDrops    AuthoredKind = "accounting_drops"
	AuthoredAccountingEventIDs AuthoredKind = "accounting_event_ids"
)

// AuthoredRecord retains the original composite identity. ID is the old row
// key (decimal SQLite ID for events, bucket for totals, kind for migration
// marks, and empty for tool_surface_meta). RepoKey is empty for global rows.
// Revision starts at one and increases even across tombstones. Data uses dedicated schema-1 wire records with explicit JSON field names.
type AuthoredRecord struct {
	Kind      AuthoredKind    `json:"kind"`
	RepoKey   string          `json:"repo_key"`
	ID        string          `json:"id"`
	Revision  uint64          `json:"revision"`
	Tombstone bool            `json:"tombstone"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// AuthoredMigrationMark preserves the one-shot import/rewrite bookkeeping.
type AuthoredMigrationMark struct {
	DoneAt int64 `json:"done_at"`
}

// AuthoredSessionEpoch preserves the promotion/demotion clock for one repo.
type AuthoredSessionEpoch struct {
	SessionEpoch int64 `json:"session_epoch"`
}

// AuthoredInteger stores savings metadata and the two event allocation clocks.
// Sequence IDs are the original table names, including after event deletion.
type AuthoredInteger struct {
	Value int64 `json:"value"`
}

type authoredKey struct {
	kind AuthoredKind
	repo string
	id   string
}

func (r AuthoredRecord) key() authoredKey {
	return authoredKey{r.Kind, r.RepoKey, r.ID}
}

func decodeAuthoredJSON(data []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("authored JSON has trailing content: %w", errors.Join(err, ErrAuthoredInvalid))
	}
	return nil
}

// normalizeAuthoredRecord parses the closed schema before anything is written.
// Dedicated wire types keep every supported field; unknown fields refuse.
func normalizeAuthoredRecord(r AuthoredRecord) (AuthoredRecord, error) {
	var data any
	var rowID *string
	global := false
	switch r.Kind {
	case AuthoredNotes:
		row := &authoredNoteEntry{}
		data, rowID = row, &row.ID
	case AuthoredMemories:
		row := &authoredMemoryEntry{}
		data, rowID = row, &row.ID
	case AuthoredScopes:
		row := &authoredScopeRow{}
		data, rowID, global = row, &row.Name, true
	case AuthoredNotebooks:
		row := &authoredNotebookRow{}
		data, rowID = row, &row.ID
	case AuthoredSuppressions:
		row := &authoredSuppressionEntry{}
		data, rowID = row, &row.IdentityKey
	case AuthoredPromotedTools:
		row := &authoredPromotedToolEntry{}
		data, rowID = row, &row.Tool
	case AuthoredToolSurfaceMeta:
		if r.ID != "" {
			return r, fmt.Errorf("tool_surface_meta has no separate row key: %w", ErrAuthoredInvalid)
		}
		data = &AuthoredSessionEpoch{}
	case AuthoredSavingsEvents, AuthoredCLIEvents:
		id, err := strconv.ParseInt(r.ID, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != r.ID {
			return r, fmt.Errorf("authored event ID %q is not a positive decimal row ID: %w", r.ID, ErrAuthoredInvalid)
		}
		global = true
		if r.Kind == AuthoredSavingsEvents {
			data = &authoredSavingsEvent{}
		} else {
			data = &authoredCLIEvent{}
		}
	case AuthoredSavingsTotals:
		data, global = &authoredSavingsTotalsRow{}, true
	case AuthoredSavingsMeta:
		data, global = &authoredSavingsMeta{}, true
	case AuthoredAccountingDrops:
		if !validAuthoredID(r.ID) {
			return r, fmt.Errorf("authored drop ID: %w", ErrAuthoredInvalid)
		}
		data, global = &authoredAccountingDrop{}, true
	case AuthoredAccountingEventIDs:
		parts := strings.Split(r.ID, "/")
		if len(parts) != 2 || (parts[0] != "savings" && parts[0] != "cli") {
			return r, fmt.Errorf("authored event-order identity: %w", ErrAuthoredInvalid)
		}
		if _, err := authoredEventID(parts[1]); err != nil {
			return r, err
		}
		data, global = &authoredAccountingEventID{}, true
	case AuthoredMigrationMarks:
		data = &AuthoredMigrationMark{}
	case AuthoredSequences:
		if r.ID != "savings_events" && r.ID != "cli_events" {
			return r, fmt.Errorf("unknown authored sequence %q: %w", r.ID, ErrAuthoredInvalid)
		}
		data, global = &authoredSequence{}, true
	default:
		return r, fmt.Errorf("unknown authored record kind %q: %w", r.Kind, ErrAuthoredInvalid)
	}
	if r.Revision == 0 || (global && r.RepoKey != "") {
		return r, fmt.Errorf("invalid authored revision or global scope: %w", ErrAuthoredInvalid)
	}
	if r.Tombstone {
		if len(r.Data) != 0 {
			return r, fmt.Errorf("authored tombstone carries data: %w", ErrAuthoredInvalid)
		}
		return r, nil
	}
	if bytes.Equal(bytes.TrimSpace(r.Data), []byte("null")) {
		return r, fmt.Errorf("authored record has no data: %w", ErrAuthoredInvalid)
	}
	if err := decodeAuthoredJSON(r.Data, data); err != nil {
		return r, fmt.Errorf("authored %s/%s data: %w: %w", r.Kind, r.ID, ErrAuthoredInvalid, err)
	}
	if rowID != nil && *rowID != r.ID {
		return r, fmt.Errorf("authored row ID differs from record ID: %w", ErrAuthoredInvalid)
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return r, fmt.Errorf("authored data: %w", err)
	}
	r.Data = encoded
	return r, nil
}
