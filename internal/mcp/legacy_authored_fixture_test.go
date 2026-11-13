package mcp

// These legacy constructors are test-only fixture setup. Production Server
// construction requires an explicit authored owner and never calls an implicit
// sidecar opener or a legacy importer. Native manager/adapter assertions keep
// their existing inputs and expectations through these unchanged helpers.
import (
	"path/filepath"
	"time"

	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/review"
)

// newNotesManager constructs a manager, lazily loading any existing
// notes from the sidecar. Empty cacheDir/repoPath yields a no-disk
// manager. The sidecar lives at <cacheDir>/sidecar.sqlite; any legacy
// notes.gob.gz under the per-repo cache subdir is imported once, then
// renamed to *.bak.
func newNotesManager(cacheDir, repoPath string) *notesManager {
	if cacheDir == "" || repoPath == "" {
		return &notesManager{}
	}
	sidecar, err := persistence.OpenSidecar(persistence.DefaultSidecarPath(cacheDir))
	if err != nil || sidecar == nil {
		return &notesManager{}
	}
	return newNotesManagerFromSidecar(sidecar, persistence.RepoCacheKey(repoPath), persistence.NotesDir(cacheDir, repoPath))
}

// newNotesManagerFromSidecar builds a notes manager bound to an
// already-open sidecar + repo key, importing legacyDir/notes.gob.gz
// once. Used by the daemon path where the sidecar is opened once and
// shared across managers.
func newNotesManagerFromSidecar(sidecar *persistence.SidecarStore, repoKey, legacyDir string) *notesManager {
	if sidecar == nil {
		return newNotesManagerFromRecords(nil, repoKey)
	}
	_ = sidecar.MigrateLegacyNotes(repoKey, legacyDir)
	return newNotesManagerFromRecords(sidecar, repoKey)
}

// newMemoryManager constructs a manager, lazily loading any existing
// memories from the sidecar. Empty cacheDir/repoPath yields a no-disk
// manager. The sidecar lives at <cacheDir>/sidecar.sqlite; any legacy
// memories.gob.gz under the per-repo cache subdir is imported once,
// then renamed to *.bak.
func newMemoryManager(cacheDir, repoPath string) *memoryManager {
	if cacheDir == "" || repoPath == "" {
		return &memoryManager{}
	}
	sidecar, err := persistence.OpenSidecar(persistence.DefaultSidecarPath(cacheDir))
	if err != nil || sidecar == nil {
		return &memoryManager{}
	}
	return newMemoryManagerFromSidecar(sidecar, persistence.RepoCacheKey(repoPath), persistence.MemoriesDir(cacheDir, repoPath))
}

// newMemoryManagerFromSidecar builds a memory manager bound to an
// already-open sidecar + repo key, importing legacyDir/memories.gob.gz
// once. Used by the daemon path where the sidecar is opened once and
// shared across managers.
func newMemoryManagerFromSidecar(sidecar *persistence.SidecarStore, repoKey, legacyDir string) *memoryManager {
	if sidecar == nil {
		return newMemoryManagerFromRecords(nil, repoKey)
	}
	_ = sidecar.MigrateLegacyMemories(repoKey, legacyDir)
	return newMemoryManagerFromRecords(sidecar, repoKey)
}

// newNotebookManager returns a manager whose sidecar DB lives at
// <repoPath>/.gortex/sidecar.sqlite. Empty repoPath yields a no-disk
// manager (the methods are still safe to call, they just no-op the
// persistence and Save returns an honest "not initialised" error). Any
// legacy <repoPath>/.gortex/notebook/<id>.md files are imported once,
// then renamed to <id>.md.bak.
func newNotebookManager(repoPath string) *notebookManager {
	if repoPath == "" {
		return &notebookManager{}
	}
	gortexDir := filepath.Join(repoPath, ".gortex")
	sidecar, err := persistence.OpenSidecar(persistence.DefaultSidecarPath(gortexDir))
	if err != nil || sidecar == nil {
		return &notebookManager{}
	}
	repoKey := persistence.RepoCacheKey(repoPath)
	legacyDir := filepath.Join(gortexDir, "notebook")
	_ = sidecar.MigrateLegacyNotebook(repoKey, legacyDir, importLegacyNotebookMD)
	return &notebookManager{
		sidecar:   sidecar,
		repoKey:   repoKey,
		legacyDir: legacyDir,
		ttl:       30 * 24 * time.Hour,
	}
}

// newSuppressionManager opens (or reuses) the shared sidecar at
// <cacheDir>/sidecar.sqlite and binds a suppression store to repoPath's cache
// key. Empty cacheDir/repoPath — or an unopenable sidecar — yields an in-memory
// no-op manager whose store suppresses nothing.
func newSuppressionManager(cacheDir, repoPath string) *suppressionManager {
	if cacheDir == "" || repoPath == "" {
		return &suppressionManager{store: review.NewSuppressionStore(nil)}
	}
	sidecar, err := persistence.OpenSidecar(persistence.DefaultSidecarPath(cacheDir))
	if err != nil || sidecar == nil {
		return &suppressionManager{store: review.NewSuppressionStore(nil)}
	}
	return &suppressionManager{
		store:   review.NewSuppressionStore(sidecar),
		repoKey: persistence.RepoCacheKey(repoPath),
	}
}

func newPromotedToolsManager(cacheDir, repoPath string) *promotedToolsManager {
	m := &promotedToolsManager{live: map[string]persistence.PromotedToolEntry{}}
	if cacheDir == "" || repoPath == "" {
		return m
	}
	sidecar, err := persistence.OpenSidecar(persistence.DefaultSidecarPath(cacheDir))
	if err != nil || sidecar == nil {
		return m
	}
	m.sidecar = sidecar
	m.repoKey = persistence.RepoCacheKey(repoPath)
	return m
}

// newScopeStore builds a store whose sidecar DB lives next to the given
// legacy scopes.json path. Any scopes.json present is imported once,
// then the in-memory map is hydrated from the sidecar. A nil sidecar
// (open failure) yields an in-memory-only store.
func newScopeStore(legacyPath string) *scopeStore {
	sidecarPath := persistence.DefaultSidecarPath(filepath.Dir(legacyPath))
	sidecar, _ := persistence.OpenSidecar(sidecarPath)
	return newScopeStoreFromSidecar(sidecar, legacyPath)
}

// newScopeStoreFromSidecar builds a scope store bound to an already-open
// sidecar, importing legacyPath/scopes.json once. Used by the daemon
// path where the sidecar is opened once and shared.
func newScopeStoreFromSidecar(sidecar *persistence.SidecarStore, legacyPath string) *scopeStore {
	if sidecar == nil {
		return newScopeStoreFromRecords(nil)
	}
	_ = sidecar.MigrateLegacyScopes(legacyPath)
	return newScopeStoreFromRecords(sidecar)
}
