//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// These mirrors pin the private mcp.nativeRankSource, storeExactTier and
// storeViewMatch seams without adding a producer-owned interface.
var _ interface {
	SymbolFTSStats(context.Context) (storage.SymbolFTSStats, error)
	SymbolFTSScoringSnapshot(context.Context, []string) (storage.SymbolFTSStats, map[string]int64, error)
	SymbolFTSPrefixHits(context.Context, int64, []string) (map[string]int64, error)
	SymbolFTSGenerationRows(context.Context, int64, string, int64, int) ([]storage.SymbolFTSRow, int64, error)
	SymbolFTSGenerationStats(context.Context, int64) (storage.SymbolFTSStats, error)
	TakeFreshSymbolFTSRows(int64) ([]storage.SymbolFTSRow, bool)
	TokenizeSymbolFTS(context.Context, []string) ([][]string, error)
	SharesSymbolSearchCore(any) bool
	IsNilGenerationHandle() bool
	SymbolExactHitsViewGenerations(context.Context, string, []string, []int64, int) (map[int64][]graph.SymbolHit, []int64, error)
	SymbolFTSViewGenerationRows(context.Context, []int64, string, int) (map[int64][]storage.SymbolFTSRow, map[int64]bool, error)
} = (*store)(nil)

func TestTextCatalogSeamsRefuseUnbuiltSearch(t *testing.T) {
	c, err := openCatalog(filepath.Join(t.TempDir(), "store"), catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil && !errors.Is(err, errNotBuilt) {
			t.Error(err)
		}
	})
	b := startBuild(t, c, requestFor(c, "text-seams", "V1"), "Name")
	s := b.Store.(*store)
	before := catalogState(t, c)
	files := fileNames(t, c.root)
	nodes := s.AllNodes()
	calls := []struct {
		name string
		call func(context.Context, bool) error
	}{
		{"SymbolExactHitsViewGenerations", func(ctx context.Context, empty bool) error {
			query, prefixes, generations, limit := "Name", []string{"R"}, []int64{s.ViewGeneration()}, 10
			if empty {
				query, prefixes, generations, limit = "", nil, nil, 0
			}
			_, _, err := s.SymbolExactHitsViewGenerations(ctx, query, prefixes, generations, limit)
			return err
		}},
		{"SymbolFTSGenerationRows", func(ctx context.Context, empty bool) error {
			match, limit := "name", 10
			if empty {
				match, limit = "", 0
			}
			_, _, err := s.SymbolFTSGenerationRows(ctx, s.ViewGeneration(), match, 0, limit)
			return err
		}},
		{"SymbolFTSGenerationStats", func(ctx context.Context, _ bool) error {
			_, err := s.SymbolFTSGenerationStats(ctx, s.ViewGeneration())
			return err
		}},
		{"SymbolFTSPrefixHits", func(ctx context.Context, empty bool) error {
			terms := []string{"name"}
			if empty {
				terms = nil
			}
			_, err := s.SymbolFTSPrefixHits(ctx, s.ViewGeneration(), terms)
			return err
		}},
		{"SymbolFTSScoringSnapshot", func(ctx context.Context, empty bool) error {
			terms := []string{"name"}
			if empty {
				terms = nil
			}
			_, _, err := s.SymbolFTSScoringSnapshot(ctx, terms)
			return err
		}},
		{"SymbolFTSStats", func(ctx context.Context, _ bool) error {
			_, err := s.SymbolFTSStats(ctx)
			return err
		}},
		{"SymbolFTSViewGenerationRows", func(ctx context.Context, empty bool) error {
			generations, match, limit := []int64{s.ViewGeneration()}, "name", 10
			if empty {
				generations, match, limit = nil, "", 0
			}
			_, _, err := s.SymbolFTSViewGenerationRows(ctx, generations, match, limit)
			return err
		}},
		{"TokenizeSymbolFTS", func(ctx context.Context, empty bool) error {
			texts := []string{"Name", "Name"}
			if empty {
				texts = nil
			}
			_, err := s.TokenizeSymbolFTS(ctx, texts)
			return err
		}},
		{"TakeFreshSymbolFTSRows", func(_ context.Context, empty bool) (err error) {
			defer func() {
				if p := recover(); p != nil {
					var ok bool
					err, ok = p.(error)
					if !ok {
						t.Fatalf("non-error panic: %v", p)
					}
				}
			}()
			id := s.ViewGeneration()
			if empty {
				id = 0
			}
			_, _ = s.TakeFreshSymbolFTSRows(id)
			return nil
		}},
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			for _, ctx := range []context.Context{t.Context(), cancelled} {
				for _, empty := range []bool{false, true} {
					err := tc.call(ctx, empty)
					var missing *notBuiltError
					var lifecycle *lifecycleError
					if !errors.Is(err, errNotBuilt) || !errors.As(err, &missing) || missing.Capability != "text search" || !errors.As(err, &lifecycle) || lifecycle.Kind != unsupported || lifecycle.Operation != tc.name {
						t.Fatalf("empty=%v: refusal=%v", empty, err)
					}
				}
			}
		})
	}
	if catalogState(t, c) != before || !reflect.DeepEqual(files, fileNames(t, c.root)) || !reflect.DeepEqual(nodes, s.AllNodes()) {
		t.Fatal("text-search refusal changed catalog, files or graph rows")
	}
	if !errors.Is(s.Err(), errNotBuilt) {
		t.Fatal("no-error-result seam did not retain its failure")
	}
	if _, err := c.Seal(t.Context(), b); !errors.Is(err, errNotBuilt) || !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatalf("seal hid the retained failure: %v", err)
	}
	// The expected retained failure is already checked above.
	if err := s.Close(); err != nil && !errors.Is(err, errNotBuilt) {
		t.Fatal(err)
	}
}
