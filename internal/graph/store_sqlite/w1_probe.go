package store_sqlite
import (
 "context"
 "github.com/zzet/gortex/internal/graph"
)
func (s *Store) B1ProofPathHits(ctx context.Context, q string, repos, paths []string, limit int) ([]graph.SymbolHit,error) {
 return s.searchSymbolsPathScopedContext(ctx,q,repos,paths,limit)
}
