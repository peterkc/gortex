package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"

	"github.com/zzet/gortex/internal/graph"
)

func bindingKey(site graph.SemanticBindingSite) []byte {
	return sidecarKey(bindingNS, site.RepoPrefix, site.FilePath, strconv.Itoa(site.Line), site.Name)
}
func (s *store) SemanticBindingTypes(sites []graph.SemanticBindingSite) (map[graph.SemanticBindingSite]string, error) {
	out := map[graph.SemanticBindingSite]string{}
	err := s.checkedRead(context.Background(), func(r baseRows) error {
		seen := map[graph.SemanticBindingSite]bool{}
		for _, site := range sites {
			if seen[site] {
				continue
			}
			seen[site] = true
			row, found, err := sidecarValue[graph.SemanticBindingType](r, bindingKey(site))
			if err != nil {
				return err
			}
			if found {
				if row.Site != site {
					return invalid("semantic binding key mismatch")
				}
				out[site] = row.TypeName
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) ReplaceSemanticBindingTypes(repo string, rows []graph.SemanticBindingType) error {
	return s.write(func(w *baseWrite) error {
		if err := deleteBindings(w, sidecarKey(bindingNS, repo)); err != nil {
			return err
		}
		return putBindings(w, repo, rows)
	})
}
func (s *store) ReplaceSemanticBindingTypesForFiles(repo string, files []string, rows []graph.SemanticBindingType) error {
	if len(files) == 0 {
		return nil
	}
	return s.write(func(w *baseWrite) error {
		for _, file := range uniqueStrings(files) {
			if err := deleteBindings(w, sidecarKey(bindingNS, repo, file)); err != nil {
				return err
			}
		}
		return putBindings(w, repo, rows)
	})
}
func (s *store) DeleteSemanticBindingTypesByFiles(repo string, files []string) error {
	return s.ReplaceSemanticBindingTypesForFiles(repo, files, nil)
}
func putBindings(w *baseWrite, repo string, rows []graph.SemanticBindingType) error {
	for _, row := range rows {
		row.Site.RepoPrefix = repo
		if err := putSidecar(w, bindingKey(row.Site), row); err != nil {
			return err
		}
		if err := putSidecar(w, bindingFileKey(row.Site), row.Site); err != nil {
			return err
		}
	}
	return nil
}

var _ graph.SemanticBindingTypeStore = (*store)(nil)

func bindingFileKey(site graph.SemanticBindingSite) []byte {
	return sidecarKey(bindingFileNS, site.FilePath, site.RepoPrefix, strconv.Itoa(site.Line), site.Name)
}
func deleteBinding(w *baseWrite, site graph.SemanticBindingSite) error {
	if err := w.b.Delete(bindingKey(site), nil); err != nil {
		return err
	}
	return w.b.Delete(bindingFileKey(site), nil)
}
func deleteBindings(w *baseWrite, prefix []byte) error {
	return scanSidecars[graph.SemanticBindingType](w.baseRows, prefix, func(_ []string, row graph.SemanticBindingType) (bool, error) {
		err := deleteBinding(w, row.Site)
		return err == nil, err
	})
}
func deleteFileBindings(w *baseWrite, file string) error {
	return scanSidecars[graph.SemanticBindingSite](w.baseRows, sidecarKey(bindingFileNS, file), func(_ []string, site graph.SemanticBindingSite) (bool, error) {
		err := deleteBinding(w, site)
		return err == nil, err
	})
}

func validateBindingSidecar(r baseRows, key, raw []byte) error {
	switch key[1] {
	case bindingNS:
		var row graph.SemanticBindingType
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		if !bytes.Equal(key, bindingKey(row.Site)) {
			return invalid("semantic binding key mismatch")
		}
		site, found, err := sidecarValue[graph.SemanticBindingSite](r, bindingFileKey(row.Site))
		if err != nil {
			return err
		}
		if !found || site != row.Site {
			return invalid("semantic binding file reference")
		}
	case bindingFileNS:
		var site graph.SemanticBindingSite
		if err := json.Unmarshal(raw, &site); err != nil {
			return err
		}
		if !bytes.Equal(key, bindingFileKey(site)) {
			return invalid("semantic binding file key mismatch")
		}
		row, found, err := sidecarValue[graph.SemanticBindingType](r, bindingKey(site))
		if err != nil {
			return err
		}
		if !found || row.Site != site {
			return invalid("semantic binding primary reference")
		}
	}
	return nil
}
