package persistence

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/google/uuid"
)

var (
	ErrAuthoredMigrationRequired            = errors.New("legacy authored data requires storage migrate (or the FR-19 compatibility tag)")
	ErrAuthoredMigratedSelectionUnsupported = errors.New("migrated selection not supported yet")
)

// SelectedAuthoredDB is one canonical root, DB path and durable identity.
// b-migrate owns catalog stamping and cross-catalog identity admission.
type SelectedAuthoredDB struct {
	Root     string `json:"root"`
	Path     string `json:"path"`
	Identity string `json:"identity"`
}

// AuthoredSelection is a closed, versioned record, not a live database. A fresh
// record explicitly has an empty catalog list and never claims a migrated DB.
type AuthoredSelection struct {
	Format       int                  `json:"format"`
	SelectionID  string               `json:"selection_id"`
	FreshInitID  string               `json:"fresh_init_id,omitempty"`
	MigrationID  string               `json:"migration_id,omitempty"`
	SourceDigest string               `json:"source_digest,omitempty"`
	Authored     SelectedAuthoredDB   `json:"authored"`
	Catalogs     []SelectedAuthoredDB `json:"catalogs"`
}

type authoredDBIdentity struct {
	Format       int    `json:"format"`
	SelectionID  string `json:"selection_id"`
	Identity     string `json:"identity"`
	FreshInitID  string `json:"fresh_init_id,omitempty"`
	MigrationID  string `json:"migration_id,omitempty"`
	SourceDigest string `json:"source_digest,omitempty"`
}

var authoredIdentityKey = []byte("authored/identity")

func validAuthoredID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil && parsed.String() == id
}
func readAuthoredSelection(paths AuthoredPaths) (AuthoredSelection, error) {
	raw, err := readAuthoredFile(paths.Selection)
	if err != nil {
		return AuthoredSelection{}, err
	}
	var selected AuthoredSelection
	if err = decodeAuthoredJSON(raw, &selected); err != nil {
		return selected, fmt.Errorf("authored selection: %w: %w", ErrAuthoredInvalid, err)
	}
	if selected.Format != authoredSchema {
		return selected, fmt.Errorf("authored selection schema %d, supported %d: %w", selected.Format, authoredSchema, ErrAuthoredInvalid)
	}
	if !validAuthoredID(selected.SelectionID) || !validAuthoredID(selected.Authored.Identity) || selected.Catalogs == nil {
		return selected, fmt.Errorf("authored selection identity or catalog list: %w", ErrAuthoredInvalid)
	}
	fresh := validAuthoredID(selected.FreshInitID) && selected.MigrationID == "" && selected.SourceDigest == ""
	migrated := selected.FreshInitID == "" && validAuthoredID(selected.MigrationID) && authoredDigestValid(selected.SourceDigest)
	if !fresh && !migrated {
		return selected, fmt.Errorf("authored selection initialization: %w", ErrAuthoredInvalid)
	}
	if selected.Authored.Root != paths.Root || selected.Authored.Path != paths.DB {
		return selected, fmt.Errorf("authored selection belongs to another root or path: %w", ErrAuthoredInvalid)
	}
	for _, catalog := range selected.Catalogs {
		if !filepath.IsAbs(catalog.Root) || !filepath.IsAbs(catalog.Path) || !validAuthoredID(catalog.Identity) {
			return selected, fmt.Errorf("authored selected catalog identity: %w", ErrAuthoredInvalid)
		}
	}
	if len(selected.Catalogs) != 0 {
		return selected, ErrAuthoredMigratedSelectionUnsupported
	}
	return selected, nil
}

// openSelectedAuthored never imports SQLite. Existing selections are validated
// with a private ReadOnly open before a writer can create OPTIONS or recover WAL.
func openSelectedAuthored(paths AuthoredPaths, readOnly bool) (_ *AuthoredStore, err error) {
	selected, selectionErr := readAuthoredSelection(paths)
	fresh := errors.Is(selectionErr, os.ErrNotExist)
	if selectionErr != nil && !fresh {
		return nil, selectionErr
	}
	if !fresh {
		info, err := os.Stat(paths.DB)
		if err != nil {
			return nil, fmt.Errorf("selected authored DB: %w", err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("selected authored DB is not a directory: %w", ErrAuthoredInvalid)
		}
	} else if readOnly {
		// Check an existing owner's genuine native lock before returning missing
		// selection, so the existing matching-root socket route remains available.
		if _, err := os.Stat(paths.DB); err != nil {
			return nil, fmt.Errorf("selected authored directory: %w", err)
		}
	} else {
		if _, err := os.Stat(DefaultSidecarPath(paths.DataDir)); err == nil {
			return nil, ErrAuthoredMigrationRequired
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err = os.MkdirAll(paths.DataDir, 0o700); err != nil {
			return nil, err
		}
		if err = authoredSupportedFilesystem(paths.Root); err != nil {
			return nil, err
		}
	}
	priorCandidate := false
	if fresh && !readOnly {
		if _, err = os.Lstat(paths.DB); err == nil {
			priorCandidate = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if entries, readErr := os.ReadDir(paths.Root); readErr == nil {
			for _, entry := range entries {
				if entry.Name() != "drops" && entry.Name() != "db" {
					priorCandidate = true
				}
			}
		} else if !errors.Is(readErr, os.ErrNotExist) {
			return nil, readErr
		}
		if err = os.MkdirAll(paths.DB, 0o700); err != nil {
			return nil, err
		}
	}
	lock, err := acquireAuthoredLock(paths.DB)
	if err != nil {
		return nil, err
	}
	engine := &authoredEngine{lock: lock, readOnly: readOnly}
	defer func() {
		if err != nil {
			if engine.published != nil {
				err = errors.Join(err, engine.published.Close())
			}
			if engine.db != nil {
				err = errors.Join(err, engine.db.Close())
			}
			err = errors.Join(err, lock.Close())
		}
	}()
	if fresh {
		// A different initializer may have completed before we acquired the lock.
		selected, selectionErr = readAuthoredSelection(paths)
		if selectionErr == nil {
			fresh = false
		} else if !errors.Is(selectionErr, os.ErrNotExist) {
			return nil, selectionErr
		}
	}
	if fresh {
		if readOnly {
			return nil, fmt.Errorf("selected authored record: %w", os.ErrNotExist)
		}
		if priorCandidate {
			return nil, ErrAuthoredMissingCurrent
		}
		selectionID, idErr := uuid.NewV7()
		if idErr != nil {
			return nil, idErr
		}
		identity, idErr := uuid.NewV7()
		if idErr != nil {
			return nil, idErr
		}
		selected = AuthoredSelection{Format: authoredSchema, SelectionID: selectionID.String(), FreshInitID: selectionID.String(), Authored: SelectedAuthoredDB{Root: paths.Root, Path: paths.DB, Identity: identity.String()}, Catalogs: []SelectedAuthoredDB{}}
		engine.db, err = openAuthoredPebble(paths.DB, lock, false, true)
		if err != nil {
			return nil, err
		}
		raw, encodeErr := json.Marshal(authoredDBIdentity{Format: authoredSchema, SelectionID: selected.SelectionID, Identity: selected.Authored.Identity, FreshInitID: selected.FreshInitID, MigrationID: selected.MigrationID, SourceDigest: selected.SourceDigest})
		if encodeErr != nil {
			return nil, encodeErr
		}
		batch := engine.db.NewBatch()
		if err = batch.Set(authoredIdentityKey, raw, nil); err == nil {
			err = CommitMetadata(batch)
		}
		err = errors.Join(err, batch.Close())
		if err != nil {
			return nil, err
		}
		if err = syncAuthoredDirectory(paths.DB); err != nil {
			return nil, err
		}
		if err = syncAuthoredDirectory(paths.Root); err != nil {
			return nil, err
		}
		if err = syncAuthoredDirectory(paths.DataDir); err != nil {
			return nil, err
		}
		if err = publishAuthoredSelection(paths, selected); err != nil {
			return nil, err
		}
	} else {
		engine.db, err = openAuthoredPebble(paths.DB, lock, true, false)
		if err != nil {
			return nil, err
		}
		if err = checkAuthoredIdentity(engine.db, selected); err != nil {
			return nil, err
		}
		if !readOnly {
			if err = engine.db.Close(); err != nil {
				return nil, err
			}
			engine.db = nil
			engine.db, err = openAuthoredPebble(paths.DB, lock, false, false)
			if err != nil {
				return nil, err
			}
		}
	}
	engine.published = engine.db.NewSnapshot()
	return &AuthoredStore{engine: engine, dir: paths.Root, root: true}, nil
}

// This is the sole native authored open site. The same native Lock is passed
// for validation, writable and direct-report opens; WAL remains enabled.
func openAuthoredPebble(dir string, lock *pebble.Lock, readOnly, create bool) (*pebble.DB, error) {
	return pebble.Open(dir, &pebble.Options{FS: vfs.Default, Lock: lock, DisableWAL: false, ReadOnly: readOnly, ErrorIfExists: create, ErrorIfNotExists: !create})
}

func checkAuthoredIdentity(db *pebble.DB, selected AuthoredSelection) error {
	raw, closer, err := db.Get(authoredIdentityKey)
	if err != nil {
		return fmt.Errorf("selected authored identity: %w", err)
	}
	defer closer.Close()
	var identity authoredDBIdentity
	if err = decodeAuthoredJSON(raw, &identity); err != nil {
		return fmt.Errorf("selected authored identity: %w: %w", ErrAuthoredInvalid, err)
	}
	if identity.Format != authoredSchema {
		return fmt.Errorf("authored identity schema %d, supported %d: %w", identity.Format, authoredSchema, ErrAuthoredInvalid)
	}
	if identity.SelectionID != selected.SelectionID || identity.Identity != selected.Authored.Identity || identity.FreshInitID != selected.FreshInitID || identity.MigrationID != selected.MigrationID || identity.SourceDigest != selected.SourceDigest {
		return fmt.Errorf("selected authored identity/selection ID mismatch: %w", ErrAuthoredInvalid)
	}
	return nil
}

// The owner holds the only native lock. No selected database is overwritten;
// publication follows the already-synced identity and parent directory entries.
func publishAuthoredSelection(paths AuthoredPaths, selected AuthoredSelection) (err error) {
	raw, err := json.Marshal(selected)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(paths.Root, ".selection-*")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close(); _ = os.Remove(file.Name()) }()
	if _, err = file.Write(raw); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), paths.Selection); err != nil {
		return err
	}
	return syncAuthoredDirectory(paths.Root)
}
