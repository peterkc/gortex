// R51 observer for disposable W3 exports only.
package store_sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

// W3R51CloneSQLiteRow preserves the actual stored BLOB and both nullable
// signatures. Key, projection and owner are read in the same SQL statement.
type W3R51CloneSQLiteRow struct {
	ViewGen       int64          `json:"view_gen"`
	ID            string         `json:"id"`
	Repo          string         `json:"repo"`
	Shingles      []byte         `json:"shingle_blob"`
	TokenCount    int            `json:"token_count"`
	Signature     *string        `json:"signature"`
	NodeFile      string         `json:"node_file"`
	NodeKind      graph.NodeKind `json:"node_kind"`
	NodeSignature *string        `json:"node_signature"`
}

// W3R51VisitCloneCorpus reads one quiet cut from the already-owned test Store.
// It does not open a file, take a write transaction or checkpoint. A signature
// is nil for pending, present-empty for a finalized drop, or the exact text.
func (s *Store) W3R51VisitCloneCorpus(ctx context.Context, repo string, yield func(W3R51CloneSQLiteRow) error) (int64, bool, error) {
	gen := s.viewGen
	var initialized bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
SELECT 1 FROM clone_corpus_state WHERE view_gen = ? AND repo_prefix = ?)`, gen, repo).Scan(&initialized); err != nil {
		return gen, false, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.node_id, c.repo_prefix, c.shingles, c.token_count, c.signature,
       n.repo_prefix, n.file_path, n.kind, n.clone_sig
FROM clone_shingles c
LEFT JOIN nodes n ON n.view_gen = c.view_gen AND n.id = c.node_id
WHERE c.view_gen = ? AND c.repo_prefix = ?
ORDER BY c.node_id`, gen, repo)
	if err != nil {
		return gen, initialized, err
	}
	defer rows.Close()
	for rows.Next() {
		row := W3R51CloneSQLiteRow{ViewGen: gen}
		var nodeRepo, file, kind sql.NullString
		if err := rows.Scan(&row.ID, &row.Repo, &row.Shingles, &row.TokenCount, &row.Signature,
			&nodeRepo, &file, &kind, &row.NodeSignature); err != nil {
			return gen, initialized, err
		}
		row.NodeFile, row.NodeKind = file.String, graph.NodeKind(kind.String)
		if row.ID == "" || row.Repo != repo || !nodeRepo.Valid || nodeRepo.String != repo || row.NodeFile == "" ||
			(row.NodeKind != graph.KindFunction && row.NodeKind != graph.KindMethod) || len(row.Shingles)%8 != 0 {
			return gen, initialized, fmt.Errorf("R51 clone SQLite row %q: malformed sidecar or wrong callable owner", row.ID)
		}
		if err := yield(row); err != nil {
			return gen, initialized, err
		}
	}
	return gen, initialized, rows.Err()
}
