package storetest

import (
	"errors"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// Probe only: this file is not part of the fix to be landed.
// Embedding graph.Store exposes its core methods, but not optional readers.
type enrichmentWriterOnly struct {
	graph.Store
	err error
}

func (s enrichmentWriterOnly) BulkSetReleases(string, []graph.ReleaseEnrichment) error { return s.err }
func (s enrichmentWriterOnly) DeleteReleases([]string) error                           { return s.err }
func (s enrichmentWriterOnly) BulkSetBlame(string, []graph.BlameEnrichment) error      { return s.err }
func (s enrichmentWriterOnly) DeleteBlame([]string) error                              { return s.err }

var (
	_ graph.ReleaseEnrichmentWriter = enrichmentWriterOnly{}
	_ graph.BlameEnrichmentWriter   = enrichmentWriterOnly{}
)

func TestEnrichmentWriterWithoutReaderProbe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deferred bool
		err      error
	}{
		{name: "undeclared", err: nil},
		{name: "undeclared_unsupported", err: errors.ErrUnsupported},
		{name: "declared_but_accepts_write", deferred: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := func(t *testing.T) graph.Store {
				t.Helper()
				var s graph.Store = enrichmentWriterOnly{err: tc.err}
				if _, ok := s.(graph.ReleaseEnrichmentReader); ok {
					t.Fatal("probe unexpectedly has a release reader")
				}
				if _, ok := s.(graph.BlameEnrichmentReader); ok {
					t.Fatal("probe unexpectedly has a blame reader")
				}
				return s
			}
			t.Run("Release", func(t *testing.T) { testReleaseEnrichmentSidecar(t, factory, tc.deferred) })
			t.Run("Blame", func(t *testing.T) { testBlameEnrichmentSidecar(t, factory, tc.deferred) })
		})
	}
}
