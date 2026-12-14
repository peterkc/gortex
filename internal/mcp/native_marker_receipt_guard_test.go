package mcp

import (
	"context"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/search/trigram"
	"github.com/zzet/gortex/internal/storage"
)

type markerReceiptCatalog struct {
	*store_sqlite.Catalog
	roots     func(context.Context, []string) ([]storage.Checkout, error)
	graphsErr error
}

func (c markerReceiptCatalog) CheckoutsByRootPaths(ctx context.Context, keys []string) ([]storage.Checkout, error) {
	return c.roots(ctx, keys)
}

func (c markerReceiptCatalog) ListDedicatedGraphs(ctx context.Context, family string) ([]storage.DedicatedGraph, error) {
	rows, err := c.Catalog.ListDedicatedGraphs(ctx, family)
	if err != nil {
		return nil, err
	}
	return rows, c.graphsErr
}

type markerReceiptFileReader struct {
	graph.Store
	rows map[string]graph.FileMetaRow
	err  error
}

func (r markerReceiptFileReader) FileMetasByPathsContext(context.Context, string, []string) (map[string]graph.FileMetaRow, error) {
	return r.rows, r.err
}

func TestNativeMarkerReceiptGuardsAncestorCensus(t *testing.T) {
	// These paths need not exist. The two files share every ancestor except
	// their immediate directories. Build the expected keys from the root down.
	dir := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	want := []string{dir}
	for range 128 {
		dir = filepath.Join(dir, "d")
		want = append(want, dir)
	}
	left, right := filepath.Join(dir, "left"), filepath.Join(dir, "right")
	want = append(want, left, right)
	paths := []string{filepath.Join(left, "a.go"), filepath.Join(right, "b.go")}
	readErr := &fs.PathError{Op: "read checkout roots", Path: dir, Err: fs.ErrPermission}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "complete_batches"},
		{name: "later_batch_with_rows_and_error", err: readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			var replies []storage.Checkout
			var sizes []int
			catalog := markerReceiptCatalog{roots: func(_ context.Context, keys []string) ([]storage.Checkout, error) {
				sizes = append(sizes, len(keys))
				seen = append(seen, keys...)
				row := storage.Checkout{RootPath: keys[0], CheckoutID: keys[0], Incarnation: "current"}
				replies = append(replies, row)
				if len(sizes) == 2 {
					return []storage.Checkout{row}, tc.err
				}
				return []storage.Checkout{row}, nil
			}}
			got, err := nativeMarkerFileRoots(t.Context(), catalog, paths)
			require.ElementsMatch(t, want, seen)
			require.Equal(t, []int{128, 3}, sizes)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				require.Nil(t, got, "neither the successful first batch nor the failing batch may escape")
				return
			}
			require.NoError(t, err)
			require.Equal(t, replies, got)
		})
	}
}

func TestNativeMarkerReceiptGuardsAcquisition(t *testing.T) {
	base, nodes := relationMarkerFixture(t)
	ctx := t.Context()
	const prefix = "a"
	root, ok := base.multiIndexer.RepoRoot(prefix)
	require.True(t, ok)
	rootB, ok := base.multiIndexer.RepoRoot("b")
	require.True(t, ok)
	catalog := base.materializer.Catalog.(*store_sqlite.Catalog)
	stamps, err := catalog.CheckoutsByRootPaths(ctx, []string{root})
	require.NoError(t, err)
	require.Len(t, stamps, 1)
	stamp := stamps[0]
	other, err := catalog.CheckoutsByRootPaths(ctx, []string{rootB})
	require.NoError(t, err)
	require.Len(t, other, 1)
	wrongPrefix := other[0]
	wrongPrefix.RootPath = root
	wrongIncarnation := stamp
	wrongIncarnation.Incarnation += "-previous"
	n := nodes[prefix][0]
	occurrences := []*graph.Node{n}
	hits := []trigram.Match{{Path: n.FilePath}}

	// Give each case only the wiring used by these two receipt consumers.
	server := func() *Server {
		return &Server{graph: base.graph, materializer: base.materializer, multiIndexer: base.multiIndexer,
			isRebuildSearchSelected: base.isRebuildSearchSelected}
	}
	t.Run("owned", func(t *testing.T) {
		s := server()
		require.True(t, s.nativeGraphMarker(ctx, occurrences))
		require.Equal(t, stamp, s.nativeMarkerLiteralProducer(ctx, root, prefix, hits))
	})
	t.Run("no_catalog", func(t *testing.T) {
		s := server()
		s.materializer = nil
		require.False(t, s.nativeGraphMarker(ctx, occurrences))
		require.Equal(t, storage.Checkout{}, s.nativeMarkerLiteralProducer(ctx, root, prefix, hits))
	})
	for _, tc := range []struct {
		name  string
		alter func(*Server)
	}{
		{"no_file_reader", func(s *Server) { s.graph = struct{ graph.Store }{s.graph} }},
		{"no_multi_indexer", func(s *Server) { s.multiIndexer = nil }},
		{"no_selection_hook", func(s *Server) { s.isRebuildSearchSelected = nil }},
		{"no_selected_root", func(s *Server) { s.isRebuildSearchSelected = func(string) bool { return false } }},
		{"different_root_selected", func(s *Server) { s.isRebuildSearchSelected = func(path string) bool { return path == rootB } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := server()
			tc.alter(s)
			require.False(t, s.nativeGraphMarker(ctx, occurrences))
		})
	}
	t.Run("unregistered_prefix", func(t *testing.T) {
		unknown := *n
		unknown.RepoPrefix = "unregistered"
		root, ok := base.multiIndexer.RepoRoot(unknown.RepoPrefix)
		require.False(t, ok)
		require.Empty(t, root)
		require.False(t, server().nativeGraphMarker(ctx, []*graph.Node{&unknown}))
	})

	readErr := &fs.PathError{Op: "read checkout receipts", Path: root, Err: fs.ErrPermission}
	for _, tc := range []struct {
		name                string
		exact, census       []storage.Checkout
		exactErr, censusErr error
	}{
		{name: "missing_registration", census: stamps},
		{name: "duplicate_registration", exact: []storage.Checkout{stamp, wrongIncarnation}, census: stamps},
		// Both lookups agree on the owner so only its catalog prefix is wrong.
		{name: "wrong_registration_prefix", exact: []storage.Checkout{wrongPrefix}, census: []storage.Checkout{wrongPrefix}},
		{name: "exact_lookup_rows_with_error", exact: stamps, census: stamps, exactErr: readErr},
		{name: "ancestor_lookup_rows_with_error", exact: stamps, census: stamps, censusErr: readErr},
		{name: "missing_ancestor_owner", exact: stamps},
		{name: "ambiguous_ancestor_owner", exact: stamps, census: []storage.Checkout{stamp, wrongIncarnation}},
		{name: "ancestor_owner_wrong_incarnation", exact: stamps, census: []storage.Checkout{wrongIncarnation}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := server()
			s.materializer = &graphview.Materializer{Catalog: markerReceiptCatalog{Catalog: catalog,
				roots: func(_ context.Context, keys []string) ([]storage.Checkout, error) {
					if len(keys) == 1 && keys[0] == root {
						return tc.exact, tc.exactErr
					}
					require.Contains(t, keys, root)
					return tc.census, tc.censusErr
				},
			}}
			require.False(t, s.nativeGraphMarker(ctx, occurrences))
			require.Equal(t, storage.Checkout{}, s.nativeMarkerLiteralProducer(ctx, root, prefix, hits))
		})
	}
	t.Run("prefix_lookup_rows_with_error", func(t *testing.T) {
		s := server()
		s.materializer = &graphview.Materializer{Catalog: markerReceiptCatalog{
			Catalog: catalog, roots: catalog.CheckoutsByRootPaths, graphsErr: readErr,
		}}
		require.False(t, s.nativeGraphMarker(ctx, occurrences))
		require.Equal(t, storage.Checkout{}, s.nativeMarkerLiteralProducer(ctx, root, prefix, hits))
	})
	t.Run("file_lookup_rows_with_error", func(t *testing.T) {
		s := server()
		reader := s.graph.(nativeMarkerFileReader)
		rows, err := reader.FileMetasByPathsContext(ctx, prefix, []string{n.FilePath})
		require.NoError(t, err)
		require.NotEmpty(t, rows[n.FilePath].ContentHash)
		s.graph = markerReceiptFileReader{Store: s.graph, rows: rows}
		require.True(t, s.nativeGraphMarker(ctx, occurrences))
		s.graph = markerReceiptFileReader{Store: s.graph, rows: rows, err: &fs.PathError{
			Op: "read file receipts", Path: n.FilePath, Err: fs.ErrPermission,
		}}
		require.False(t, s.nativeGraphMarker(ctx, occurrences))
	})
}
