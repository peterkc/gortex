package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/zzet/gortex/internal/graph/store_sqlite"
)

// load is intentionally graph-only: it does not build FTS or indexer sidecars.
func load(linked, destination string) error {
	start := time.Now()
	if err := outputPath(destination); err != nil {
		return err
	}
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("destination exists: %s", destination)
	} else if !os.IsNotExist(err) {
		return err
	}
	a, err := readArtifact(linked)
	if err != nil {
		return err
	}
	decodeSeconds := time.Since(start).Seconds()
	writeStart := time.Now()
	store, err := store_sqlite.Open(destination)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = store.Close()
		}
	}()
	if !store.BeginCoordinatedBulkLoad() {
		return errors.New("fresh-store bulk path did not engage")
	}
	for i := 0; i < len(a.Nodes); i += 2000 {
		if err := store.AddBatchChecked(a.Nodes[i:min(i+2000, len(a.Nodes))], nil); err != nil {
			return err
		}
	}
	for i := 0; i < len(a.Edges); i += 10000 {
		if err := store.AddBatchChecked(nil, a.Edges[i:min(i+10000, len(a.Edges))]); err != nil {
			return err
		}
	}
	insertSeconds := time.Since(writeStart).Seconds()
	finalizeStart := time.Now()
	if err := store.EndCoordinatedBulkLoad(); err != nil {
		return err
	}
	finalizeSeconds := time.Since(finalizeStart).Seconds()
	stats := store.Stats()
	if err := store.Close(); err != nil {
		return err
	}
	closed = true
	info, err := os.Stat(destination)
	if err != nil {
		return err
	}
	m, err := finishMetrics("load", start, map[string]any{"decode_seconds": decodeSeconds, "insert_seconds": insertSeconds, "finalize_seconds": finalizeSeconds, "sqlite_bytes": info.Size(), "stats": stats, "input_nodes": len(a.Nodes), "input_edges": len(a.Edges)})
	if err != nil {
		return err
	}
	if err := writeJSON(destination+".metrics.json", m); err != nil {
		return err
	}
	b, _ := json.Marshal(m)
	fmt.Println(string(b))
	return nil
}
