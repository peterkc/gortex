package serverstack

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/testenv"
)

// TestCloseReleasesTheGlobalMemoriesSidecar pins that Close releases the
// user-level memories store too. InitMemories mounts it unconditionally at
// platform.MemoriesDir(), under no directory the SideStores config names, so
// a stack that configured no side stores at all still opened one sidecar —
// and Close only knew about the ones it had been handed.
//
// The consequence is platform-specific: POSIX deletes a file with an open
// handle, Windows refuses. A test whose home lives under t.TempDir() there
// fails its own cleanup with "TempDir RemoveAll cleanup: ... The process
// cannot access the file because it is being used by another process", which
// is how internal/serverstack's lease test failed on the Windows shard.
func TestCloseReleasesTheGlobalMemoriesSidecar(t *testing.T) {
	testenv.Sandbox(t)

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	conf := config.Default()
	conf.Semantic.Enabled = false

	stack, err := NewSharedServer(SharedServerConfig{
		Lifecycle:   LifecycleDaemon,
		Index:       repo,
		BackendPath: filepath.Join(base, "store.sqlite"),
		Config:      conf,
		Logger:      zap.NewNop(),
		// Sandbox isolates the DataDir ledger; keep the legacy source private too.
		SavingsLegacyJSON: filepath.Join(base, "savings.json"),
	})
	if err != nil {
		t.Fatalf("NewSharedServer: %v", err)
	}

	sidecar := persistence.DefaultSidecarPath(platform.MemoriesDir())
	paths, err := persistence.ResolveAuthoredPaths(platform.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.Selection); err != nil {
		t.Fatalf("the stack opened no native authored store: %v", err)
	}
	held := stack.Authored.Sidecar(sidecar)
	if _, err := held.LoadMemoriesRows(persistence.RepoCacheKey("global")); err != nil {
		t.Fatal(err)
	}

	if err := stack.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Close must have evicted it from the shared cache, so asking again
	// builds a fresh handle. Same pointer means the old one is still open.
	freshOwner := persistence.NewAuthoredService(platform.DataDir())
	t.Cleanup(func() { _ = freshOwner.Close() })
	reopened := freshOwner.Sidecar(sidecar)
	if _, err := reopened.LoadMemoriesRows(persistence.RepoCacheKey("global")); err != nil {
		t.Fatal(err)
	}
	if reopened == held {
		t.Fatal("Close left the global memories sidecar open: on Windows its handle pins the file and the test's own TempDir cleanup fails")
	}
}
