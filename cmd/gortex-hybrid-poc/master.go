package main

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// master is a candidate-lookup index, not a replacement graph.Store. Native
// resolution still hydrates language, visibility, scope and other metadata
// from the owning repository database.
func buildMaster(source, repository, output string) error {
	start := time.Now()
	if err := outputPath(output); err != nil {
		return err
	}
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	cmd := exec.Command("git", "-C", source, "rev-list", "--max-parents=0", "HEAD")
	roots, err := cmd.Output()
	if err != nil {
		return err
	}
	rootCommit := strings.TrimSpace(string(roots))
	if len(rootCommit) != 40 || strings.Contains(rootCommit, "\n") {
		return fmt.Errorf("need one SHA-1 root commit, got %q", rootCommit)
	}
	repoID := fmt.Sprintf("%x", sha256.Sum256([]byte(rootCommit+"\n.")))
	input, err := readReference(repository)
	if err != nil {
		return err
	}
	defer input.Close()
	db, err := sql.Open("sqlite", output)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	schema := `CREATE TABLE repositories (id TEXT PRIMARY KEY,root_commit TEXT NOT NULL,relative_path TEXT NOT NULL);
 CREATE TABLE symbols (name TEXT NOT NULL,qualified_name TEXT NOT NULL,kind TEXT NOT NULL,node_id TEXT NOT NULL,file_path TEXT NOT NULL,repo TEXT NOT NULL,PRIMARY KEY(repo,node_id));
 CREATE TABLE cross_repo_edges (from_repo TEXT NOT NULL,from_id TEXT NOT NULL,to_repo TEXT NOT NULL,to_id TEXT NOT NULL,kind TEXT NOT NULL,file_path TEXT NOT NULL,line INTEGER NOT NULL);`
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO repositories VALUES(?,?,?)", repoID, rootCommit, "."); err != nil {
		return err
	}
	// Include package/file anchors for directory-based import lookup. Non-public
	// members are not advertised; package-level functions/values remain top-level.
	rows, err := input.Query(`SELECT name,qual_name,kind,id,file_path FROM nodes WHERE view_gen=0 AND external IS NOT 1 AND file_path<>'' AND
 (kind IN ('file','package','module','function','type','interface','constant','variable','macro','enum_member') OR
 (kind IN ('method','field') AND (visibility='public' OR is_exported=1)))`)
	if err != nil {
		return err
	}
	defer rows.Close()
	stmt, err := tx.Prepare("INSERT INTO symbols VALUES(?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	count := 0
	byKind := map[string]int{}
	for rows.Next() {
		var name, qn, kind, id, path string
		if err := rows.Scan(&name, &qn, &kind, &id, &path); err != nil {
			return err
		}
		if strings.HasPrefix(path, "/") {
			return fmt.Errorf("absolute symbol path: %s", path)
		}
		if _, err := stmt.Exec(name, qn, kind, id, path, repoID); err != nil {
			return err
		}
		count++
		byKind[kind]++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.Exec(`CREATE INDEX symbols_name ON symbols(name); CREATE INDEX symbols_qualified ON symbols(qualified_name); CREATE INDEX symbols_file ON symbols(file_path); CREATE INDEX symbols_repo_name ON symbols(repo,name);`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	st, err := os.Stat(output)
	if err != nil {
		return err
	}
	return reportMetrics("master", output, start, map[string]any{"repository_rows": 1, "root_commit": rootCommit, "repository_id": repoID, "symbol_rows": count, "symbols_by_kind": byKind, "cross_repo_edges": 0, "sqlite_bytes": st.Size()})
}
