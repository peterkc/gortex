package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

var (
	_ graph.FileMtimeWriter        = (*store)(nil)
	_ graph.FileMtimeReader        = (*store)(nil)
	_ graph.FileMtimeReplacer      = (*store)(nil)
	_ graph.FileMtimeDeleter       = (*store)(nil)
	_ graph.FileMetaWriter         = (*store)(nil)
	_ graph.FileMetaRepoReplacer   = (*store)(nil)
	_ graph.FileMetaReader         = (*store)(nil)
	_ graph.FileMetaPathReader     = (*store)(nil)
	_ graph.FileReceiptPager       = (*store)(nil)
	_ graph.FileIndexFailureReader = (*store)(nil)
	_ graph.FileIndexFailureWriter = (*store)(nil)
	_ graph.RepoIndexStateReader   = (*store)(nil)
	_ graph.RepoIndexStateWriter   = (*store)(nil)
)

func (s *store) SetFileMetas(repo string, rows []graph.FileMetaRow) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			if err := putSidecar(w, sidecarKey(fileMetaNS, repo, row.FilePath), row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) ReplaceFileMetas(repo string, rows []graph.FileMetaRow) error {
	return s.write(func(w *baseWrite) error {
		if err := deleteSidecarPrefix(w, sidecarKey(fileMetaNS, repo)); err != nil {
			return err
		}
		for _, row := range rows {
			if err := putSidecar(w, sidecarKey(fileMetaNS, repo, row.FilePath), row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteFileMetasByFiles(repo string, files []string) error {
	return s.write(func(w *baseWrite) error {
		for _, file := range files {
			if err := w.b.Delete(sidecarKey(fileMetaNS, repo, file), nil); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) FileMetasForRepo(repo string) ([]graph.FileMetaRow, error) {
	return s.FileMetasForRepoContext(context.Background(), repo)
}
func (s *store) FileMetasForRepoContext(ctx context.Context, repo string) ([]graph.FileMetaRow, error) {
	out := []graph.FileMetaRow{}
	err := s.readContext(ctx, func(r baseRows) error {
		return scanSidecars(r, sidecarKey(fileMetaNS, repo), func(_ []string, row graph.FileMetaRow) (bool, error) {
			out = append(out, row)
			return true, ctx.Err()
		})
	})
	return out, err
}
func (s *store) FileMetasByPaths(repo string, files []string) (map[string]graph.FileMetaRow, error) {
	return s.FileMetasByPathsContext(context.Background(), repo, files)
}
func (s *store) FileMetasByPathsContext(ctx context.Context, repo string, files []string) (map[string]graph.FileMetaRow, error) {
	out := make(map[string]graph.FileMetaRow, len(files))
	err := s.readContext(ctx, func(r baseRows) error {
		for _, file := range files {
			row, found, err := sidecarValue[graph.FileMetaRow](r, sidecarKey(fileMetaNS, repo, file))
			if err != nil {
				return err
			}
			if found {
				out[file] = row
			}
		}
		return nil
	})
	return out, err
}
func (s *store) ReplaceFileIndexFailures(repo string, failures []graph.FileIndexFailure) error {
	return s.write(func(w *baseWrite) error {
		if err := deleteSidecarPrefix(w, sidecarKey(fileFailureNS, repo)); err != nil {
			return err
		}
		for _, row := range failures {
			row.RepoPrefix = repo
			if err := putSidecar(w, sidecarKey(fileFailureNS, repo, row.Path), row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) FileIndexFailuresForRepo(repo string) ([]graph.FileIndexFailure, error) {
	out := []graph.FileIndexFailure{}
	err := s.readContext(context.Background(), func(r baseRows) error {
		return scanSidecars(r, sidecarKey(fileFailureNS, repo), func(_ []string, row graph.FileIndexFailure) (bool, error) {
			out = append(out, row)
			return true, nil
		})
	})
	return out, err
}
func (s *store) SetRepoIndexState(row graph.RepoIndexState) error {
	return s.write(func(w *baseWrite) error { return putSidecar(w, sidecarKey(repoStateNS, row.RepoPrefix), row) })
}
func (s *store) GetRepoIndexState(repo string) (row graph.RepoIndexState, found bool, err error) {
	err = s.readContext(context.Background(), func(r baseRows) error {
		row, found, err = sidecarValue[graph.RepoIndexState](r, sidecarKey(repoStateNS, repo))
		return err
	})
	return
}
func (s *store) SetProducerState(row storage.ProducerCompleteness) error {
	return s.SetProducerStates([]storage.ProducerCompleteness{row})
}
func (s *store) SetProducerStates(rows []storage.ProducerCompleteness) error {
	for _, row := range rows {
		if row.Producer == "" || !slices.Contains([]storage.ProducerState{
			storage.ProducerStateComplete, storage.ProducerStateIncomplete, storage.ProducerStateBuilding,
			storage.ProducerStateUnavailable, storage.ProducerStateDisabledByConfig,
		}, row.State) {
			return fmt.Errorf("%w: producer or state", storage.ErrGenerationMaskInvalidValue)
		}
	}
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			token, err := randomToken()
			if err != nil {
				return err
			}
			if err := putSidecar(w, sidecarKey(producerNS, row.Producer), producerPayload{ProducerCompleteness: row, WriteID: token}); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) ProducerStates() ([]storage.ProducerCompleteness, error) {
	out := []storage.ProducerCompleteness{}
	err := s.readContext(context.Background(), func(r baseRows) error {
		return effectiveProducerRows(r, s.producerRecords(), s.ViewGeneration(), func(row storage.ProducerCompleteness) error { out = append(out, row); return nil })
	})
	return out, err
}
func (s *store) WriteDerivationStamps(ctx context.Context, stamps map[string]int) error {
	if err := contextError(ctx, "write derivation stamps", versionRef{}); err != nil {
		return err
	}
	for pass, version := range stamps {
		if pass == "" || version < 1 {
			return fmt.Errorf("%w: pass %q version %d", storage.ErrDerivationStampInvalid, pass, version)
		}
	}
	return s.write(func(w *baseWrite) error {
		for pass, version := range stamps {
			if err := putSidecar(w, sidecarKey(derivationNS, pass), version); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
}
func (s *store) DerivationStamps(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	err := s.readContext(ctx, func(r baseRows) error {
		return scanSidecars(r, sidecarKey(derivationNS), func(parts []string, version int) (bool, error) {
			if len(parts) != 1 {
				return false, invalid("invalid derivation key")
			}
			out[parts[0]] = version
			return true, ctx.Err()
		})
	})
	return out, err
}
func (s *store) WriteInputManifest(ctx context.Context, meta storage.InputManifestMeta, entries []storage.InputManifestEntry) error {
	if err := contextError(ctx, "write input manifest", versionRef{}); err != nil {
		return err
	}
	if meta.ManifestVersion == 0 {
		meta.ManifestVersion = storage.InputManifestVersion
	}
	if meta.ManifestVersion != storage.InputManifestVersion || meta.PolicyDigest == "" || meta.EntryCount != 0 && meta.EntryCount != len(entries) {
		return storage.ErrInputManifestInvalid
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		p := entry.FilePath
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "../") || strings.Contains(p, `\`) || path.Clean(p) != p || seen[p] ||
			!slices.Contains([]storage.InputManifestEntryState{storage.InputManifestPresent, storage.InputManifestAbsent, storage.InputManifestOpaque, storage.InputManifestHeadEqual}, entry.State) ||
			!slices.Contains([]storage.InputManifestAdmission{storage.InputManifestAdmitted, storage.InputManifestExcluded, storage.InputManifestUnknownLanguage, storage.InputManifestOversized, storage.InputManifestUnreadable, storage.InputManifestNotApplicable}, entry.Admission) {
			return storage.ErrInputManifestInvalid
		}
		seen[p] = true
	}
	meta.EntryCount = len(entries)
	return s.write(func(w *baseWrite) error {
		if err := deleteSidecarPrefix(w, sidecarKey(manifestEntryNS)); err != nil {
			return err
		}
		for _, entry := range entries {
			if err := putSidecar(w, sidecarKey(manifestEntryNS, entry.FilePath), entry); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return putSidecar(w, sidecarKey(manifestMetaNS), meta)
	})
}
func (s *store) InputManifest(ctx context.Context) (meta storage.InputManifestMeta, entries []storage.InputManifestEntry, found bool, err error) {
	err = s.readContext(ctx, func(r baseRows) error {
		meta, found, err = sidecarValue[storage.InputManifestMeta](r, sidecarKey(manifestMetaNS))
		if err != nil || !found {
			return err
		}
		if meta.ManifestVersion != storage.InputManifestVersion {
			return storage.ErrInputManifestInvalid
		}
		entries = []storage.InputManifestEntry{}
		if err := scanSidecars(r, sidecarKey(manifestEntryNS), func(_ []string, entry storage.InputManifestEntry) (bool, error) {
			entries = append(entries, entry)
			return true, ctx.Err()
		}); err != nil {
			return err
		}
		if meta.EntryCount != len(entries) {
			return storage.ErrInputManifestIncomplete
		}
		return nil
	})
	return
}

func (s *store) BulkSetFileMtimes(repo string, mtimes map[string]int64) error {
	return s.write(func(w *baseWrite) error {
		for file, mtime := range mtimes {
			if err := putSidecar(w, sidecarKey(fileMtimeNS, repo, file), mtime); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) ReplaceFileMtimes(repo string, mtimes map[string]int64) error {
	if len(mtimes) == 0 {
		return nil
	}
	return s.write(func(w *baseWrite) error {
		if err := deleteSidecarPrefix(w, sidecarKey(fileMtimeNS, repo)); err != nil {
			return err
		}
		for file, mtime := range mtimes {
			if err := putSidecar(w, sidecarKey(fileMtimeNS, repo, file), mtime); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteFileMtimes(repo string, paths []string) error {
	return s.write(func(w *baseWrite) error {
		for _, file := range paths {
			if err := w.b.Delete(sidecarKey(fileMtimeNS, repo, file), nil); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) LoadFileMtimes(repo string) map[string]int64 {
	out := map[string]int64{}
	s.must(s.readContext(context.Background(), func(r baseRows) error {
		return scanSidecars(r, sidecarKey(fileMtimeNS, repo), func(parts []string, mtime int64) (bool, error) {
			if len(parts) != 2 {
				return false, invalid("invalid mtime key")
			}
			out[parts[1]] = mtime
			return true, nil
		})
	}))
	return out
}
func (s *store) FileReceiptHighWater(repo string) (high string, err error) {
	err = s.readContext(context.Background(), func(r baseRows) (err error) {
		prefix := sidecarKey(fileMtimeNS, repo)
		it, err := r.r.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, it.Close()) }()
		if it.Last() {
			parts, err := sidecarParts(it.Key())
			if err != nil {
				return err
			}
			if len(parts) != 2 {
				return invalid("invalid mtime key")
			}
			high = parts[1]
		}
		return it.Error()
	})
	return
}
func (s *store) FileReceiptPage(repo, after, high string, limit int, includeContent bool) ([]graph.FileReceipt, error) {
	if limit <= 0 {
		return nil, storage.ErrCatalogInvalidValue
	}
	out := []graph.FileReceipt{}
	if after >= high {
		return out, nil
	}
	err := s.readContext(context.Background(), func(r baseRows) error {
		return scanSidecarsRange(r, append(sidecarKey(fileMtimeNS, repo, after), 0), append(sidecarKey(fileMtimeNS, repo, high), 0), func(parts []string, mtime int64) (bool, error) {
			if len(parts) != 2 {
				return false, invalid("invalid mtime key")
			}
			file := parts[1]
			row := graph.FileReceipt{FilePath: file, MtimeNS: mtime}
			if includeContent {
				graphPath := filepath.FromSlash(file)
				if repo != "" {
					graphPath = repo + "/" + graphPath
				}
				meta, _, err := sidecarValue[graph.FileMetaRow](r, sidecarKey(fileMetaNS, repo, graphPath))
				if err != nil {
					return false, err
				}
				row.ContentHash, row.Size = meta.ContentHash, int64(meta.Size)
			}
			out = append(out, row)
			return len(out) < limit, nil
		})
	})
	return out, err
}
