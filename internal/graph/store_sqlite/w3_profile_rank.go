// The preparer specializes only the package, receiver and pinned reader method.
package store_sqlite

import (
    "context"
    "crypto/sha256"
    "encoding/json"
    "errors"
    "fmt"
    "math"
    "os"
    "path/filepath"

    "github.com/zzet/gortex/internal/graph"
)

func w3ProfileBits(hits []graph.SymbolHit) [][2]string {
    out := make([][2]string, 0, len(hits))
    for _, h := range hits {
        out = append(out, [2]string{h.NodeID, fmt.Sprintf("%016x", math.Float64bits(h.Score))})
    }
    return out
}

func (s *Store) W3ProfileRank(ctx context.Context) (err error) {
    queries, err := os.ReadFile(os.Getenv("W3_PROFILE_QUERIES"))
    if err != nil { return err }
    if fmt.Sprintf("%x", sha256.Sum256(queries)) != "66c25de374996ceecb15827d235b200d3e92d36564689b1cd9a20da74c4a0f19" { return errors.New("W3 rank query bytes differ") }
    var cases []struct { ID, Text string; Repos, Paths []string; Limit int }
    if err := json.Unmarshal(queries, &cases); err != nil { return err }
    f, err := os.OpenFile(filepath.Join(os.Getenv("W3_OUT"), "profile-ranks.ndjson"),os.O_WRONLY|os.O_EXCL|os.O_CREATE,0600)
    if err != nil { return err }
    defer func() { err = errors.Join(err, f.Close()) }()
    enc := json.NewEncoder(f)
    for _, q := range cases {
        hits, err := s.searchSymbolsPathScopedContext(ctx,q.Text,q.Repos,q.Paths,q.Limit)
        if err != nil { return fmt.Errorf("query %s: %w", q.ID, err) }
        if err := enc.Encode([3]any{"rank-ordered",q.ID,w3ProfileBits(hits)}); err != nil { return err }
    }
    return nil
}
