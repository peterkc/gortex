package main

import (
	"context"
	"database/sql"
 "crypto/sha256"
 "fmt"
 "strings"
 "sort"
	"encoding/json"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"time"

	// The product package registers the exact and folded checkout path collations.
	_ "github.com/zzet/gortex/internal/graph/store_sqlite"
)

func main() {
	if len(os.Args) != 2 || !filepath.IsAbs(os.Args[1]) {
		log.Fatal("expected an absolute path to the standalone SQLite copy")
	}
	path := url.URL{Scheme: "file", Path: os.Args[1], RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", path.String())
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	counts := make(map[string]int, 4)
	for _, table := range []string{"nodes", "edges", "files", "symbol_fts"} {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			log.Fatal(err)
		}
		counts[table] = n
	}
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity); err != nil {
		log.Fatal(err)
	}
	if integrity != "ok" {
		log.Fatalf("quick_check: %s", integrity)
	}
	rows, err := db.QueryContext(ctx, "SELECT hex(node_id), hex(repo_prefix), hex(tokens) FROM symbol_fts")
	if err != nil { log.Fatal(err) }
	multiset := make(map[string]int)
	for rows.Next() {
		var fields [3]string
		if err := rows.Scan(&fields[0], &fields[1], &fields[2]); err != nil { log.Fatal(err) }
		d := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(fields[:], "|"))))
		multiset[d]++
	}
	if err := rows.Err(); err != nil { log.Fatal(err) }
	if err := rows.Close(); err != nil { log.Fatal(err) }
	keys := make([]string, 0, len(multiset))
	for row := range multiset { keys = append(keys, row) }
	sort.Strings(keys)
	h := sha256.New()
	for _, row := range keys { fmt.Fprintf(h, "%s:%d\n", row, multiset[row]) }
	fmt.Fprintf(os.Stderr, "logical_symbol_fts_sha256=%x\n", h.Sum(nil))
	if fmt.Sprintf("%x", h.Sum(nil)) != "9a116c1268509758c72440c0ae069710a866287d72bcee46b05c7c692e92c53f" {
		log.Fatal("logical FTS multiset differs from W1 P2 receipt")
	}
	if err := db.Close(); err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(counts); err != nil {
		log.Fatal(err)
	}
}
