// Command gortex-bundle-poc is an out-of-tree proof of concept for reusing a
// Gortex index built elsewhere. It works on a stopped, schema-pinned store file
// and never touches Gortex packages, so it cannot conflict with upstream
// changes to the indexer or store.
//
// adopt: for each recorded file of one repo prefix whose stored BLAKE3
// content hash equals the hash of the file at --root, replace the recorded
// mtime with the local one. Daemon warmup then treats the file as unchanged
// instead of re-parsing it.
package main

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zeebo/blake3"
	_ "modernc.org/sqlite"
)

// schemaVersion is the only store layout this tool understands
// (internal/graph/store_sqlite/schema_version.go at b36a02d0).
const schemaVersion = 21

func main() {
	if len(os.Args) < 2 || os.Args[1] != "adopt" {
		fmt.Fprintln(os.Stderr, "usage: gortex-bundle-poc adopt --store PATH --root DIR --prefix NAME")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("adopt", flag.ExitOnError)
	store := fs.String("store", "", "stopped store.sqlite to rewrite")
	root := fs.String("root", "", "local checkout of the indexed commit")
	prefix := fs.String("prefix", "", "repo prefix the index was built under")
	_ = fs.Parse(os.Args[2:])
	if *store == "" || *root == "" || *prefix == "" {
		fs.Usage()
		os.Exit(2)
	}
	res, err := adopt(*store, *root, *prefix)
	if err != nil {
		fmt.Fprintln(os.Stderr, "adopt:", err)
		os.Exit(1)
	}
	fmt.Printf("recorded=%d hashed=%d adopted=%d mismatched=%d missing=%d unhashed=%d\n",
		res.recorded, res.hashed, res.adopted, res.mismatched, res.missing, res.recorded-res.hashed)
}

type result struct{ recorded, hashed, adopted, mismatched, missing int }

type row struct {
	path, hash string
}

func adopt(storePath, root, prefix string) (result, error) {
	var res result
	if _, err := os.Stat(storePath); err != nil {
		return res, err
	}
	db, err := sql.Open("sqlite", storePath)
	if err != nil {
		return res, err
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return res, err
	}
	if version != schemaVersion {
		return res, fmt.Errorf("store schema %d, tool supports only %d", version, schemaVersion)
	}

	// file_mtimes keys are repo-relative; files keys carry the prefix.
	rows, err := db.Query(`
		SELECT m.file_path, COALESCE(f.content_hash, '')
		FROM file_mtimes m
		LEFT JOIN files f ON f.view_gen = 0 AND f.repo_prefix = m.repo_prefix
			AND f.file_path = m.repo_prefix || '/' || m.file_path
		WHERE m.view_gen = 0 AND m.repo_prefix = ?`, prefix)
	if err != nil {
		return res, err
	}
	var recs []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.path, &r.hash); err != nil {
			rows.Close()
			return res, err
		}
		recs = append(recs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return res, err
	}
	if err := rows.Close(); err != nil {
		return res, err
	}
	if len(recs) == 0 {
		return res, fmt.Errorf("no recorded files for prefix %q", prefix)
	}

	tx, err := db.Begin()
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	upd, err := tx.Prepare(`UPDATE file_mtimes SET mtime_ns = ? WHERE view_gen = 0 AND repo_prefix = ? AND file_path = ?`)
	if err != nil {
		return res, err
	}
	defer upd.Close()

	for _, r := range recs {
		res.recorded++
		if r.hash == "" {
			continue // no receipt: leave stale so warmup re-parses it
		}
		res.hashed++
		abs := filepath.Join(root, filepath.FromSlash(r.path))
		src, err := os.ReadFile(abs)
		if errors.Is(err, os.ErrNotExist) {
			res.missing++
			continue
		}
		if err != nil {
			return res, err
		}
		sum := blake3.Sum256(src)
		if hex.EncodeToString(sum[:]) != r.hash {
			res.mismatched++ // changed locally, or hashed after a transform
			continue
		}
		info, err := os.Stat(abs)
		if err != nil {
			return res, err
		}
		if _, err := upd.Exec(info.ModTime().UnixNano(), prefix, r.path); err != nil {
			return res, err
		}
		res.adopted++
	}
	return res, tx.Commit()
}
