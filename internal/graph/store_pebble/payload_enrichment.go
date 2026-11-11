package store_pebble

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

var _ graph.EnrichmentStateStore = (*store)(nil)

func (s *store) SetEnrichmentState(row graph.EnrichmentState) error {
	return s.write(func(w *baseWrite) error {
		return putSidecar(w, sidecarKey(enrichmentStateNS, row.RepoPrefix, row.Provider), row)
	})
}
func (s *store) GetEnrichmentState(repo, provider string) (row graph.EnrichmentState, found bool, err error) {
	err = s.readContext(context.Background(), func(r baseRows) error {
		row, found, err = sidecarValue[graph.EnrichmentState](r, sidecarKey(enrichmentStateNS, repo, provider))
		return err
	})
	return
}
func putEnrichment(w *baseWrite, namespace, repoNS byte, id, repo string, value any) error {
	old, found, err := sidecarValue[string](w.baseRows, sidecarKey(repoNS, id))
	if err != nil {
		return err
	}
	if found && old != repo {
		return storage.ErrCatalogInvalidValue
	}
	if err := putSidecar(w, sidecarKey(namespace, id), value); err != nil {
		return err
	}
	if err := putSidecar(w, sidecarKey(repoNS, id), repo); err != nil {
		return err
	}
	return putSidecar(w, sidecarKey(repoNS, repo, id), id)
}
func deleteEnrichment(s *store, namespace, repoNS byte, ids []string) error {
	return s.write(func(w *baseWrite) error {
		for _, id := range ids {
			repo, found, err := sidecarValue[string](w.baseRows, sidecarKey(repoNS, id))
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			for _, key := range [][]byte{sidecarKey(namespace, id), sidecarKey(repoNS, id), sidecarKey(repoNS, repo, id)} {
				if err := w.b.Delete(key, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
func enrichmentRows[T any](s *store, namespace, repoNS byte, repo string) []T {
	out := []T{}
	s.must(s.readContext(context.Background(), func(r baseRows) error {
		if repo == "" {
			return scanSidecars(r, sidecarKey(namespace), func(_ []string, row T) (bool, error) { out = append(out, row); return true, nil })
		}
		return scanSidecars(r, sidecarKey(repoNS, repo), func(parts []string, id string) (bool, error) {
			// Two-component entries are the repo lookup; one-component entries
			// above it locate the owner without scanning on bounded deletes.
			if len(parts) != 2 {
				return true, nil
			}
			row, found, err := sidecarValue[T](r, sidecarKey(namespace, id))
			if err != nil {
				return false, err
			}
			if !found {
				return false, invalid("missing enrichment row")
			}
			out = append(out, row)
			return true, nil
		})
	}))
	return out
}

var _ graph.ChurnEnrichmentWriter = (*store)(nil)
var _ graph.ChurnEnrichmentReader = (*store)(nil)

func (s *store) BulkSetChurn(repo string, rows []graph.ChurnEnrichment) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			row.RepoPrefix = repo
			if err := putEnrichment(w, churnNS, churnRepoNS, row.NodeID, repo, row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteChurn(ids []string) error {
	return deleteEnrichment(s, churnNS, churnRepoNS, ids)
}
func (s *store) ChurnRows(repo string) []graph.ChurnEnrichment {
	return enrichmentRows[graph.ChurnEnrichment](s, churnNS, churnRepoNS, repo)
}

var _ graph.CoverageEnrichmentWriter = (*store)(nil)
var _ graph.CoverageEnrichmentReader = (*store)(nil)

func (s *store) BulkSetCoverage(repo string, rows []graph.CoverageEnrichment) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			row.RepoPrefix = repo
			if err := putEnrichment(w, coverageNS, coverageRepoNS, row.NodeID, repo, row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteCoverage(ids []string) error {
	return deleteEnrichment(s, coverageNS, coverageRepoNS, ids)
}
func (s *store) CoverageRows(repo string) []graph.CoverageEnrichment {
	return enrichmentRows[graph.CoverageEnrichment](s, coverageNS, coverageRepoNS, repo)
}

var _ graph.ReleaseEnrichmentWriter = (*store)(nil)
var _ graph.ReleaseEnrichmentReader = (*store)(nil)

func (s *store) BulkSetReleases(repo string, rows []graph.ReleaseEnrichment) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			row.RepoPrefix = repo
			if err := putEnrichment(w, releaseNS, releaseRepoNS, row.NodeID, repo, row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteReleases(ids []string) error {
	return deleteEnrichment(s, releaseNS, releaseRepoNS, ids)
}
func (s *store) ReleaseRows(repo string) []graph.ReleaseEnrichment {
	return enrichmentRows[graph.ReleaseEnrichment](s, releaseNS, releaseRepoNS, repo)
}

var _ graph.BlameEnrichmentWriter = (*store)(nil)
var _ graph.BlameEnrichmentReader = (*store)(nil)

func (s *store) BulkSetBlame(repo string, rows []graph.BlameEnrichment) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			row.RepoPrefix = repo
			if err := putEnrichment(w, blameNS, blameRepoNS, row.NodeID, repo, row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteBlame(ids []string) error {
	return deleteEnrichment(s, blameNS, blameRepoNS, ids)
}
func (s *store) BlameRows(repo string) []graph.BlameEnrichment {
	return enrichmentRows[graph.BlameEnrichment](s, blameNS, blameRepoNS, repo)
}
