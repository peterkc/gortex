package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigManagerRevisionTracksStateChanges(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "config.yaml")
	writeManagerRevisionTestFile(t, globalPath, "repos: []\n")
	manager, err := NewConfigManager(globalPath)
	if err != nil {
		t.Fatalf("new config manager: %v", err)
	}

	repoDir := t.TempDir()
	workspacePath := filepath.Join(repoDir, ".gortex.yaml")
	writeManagerRevisionTestFile(t, workspacePath, "workspace: first\n")
	initial := manager.Revision()
	manager.LoadWorkspaceConfig("repo", repoDir)
	loaded := manager.Revision()
	if loaded <= initial {
		t.Fatalf("workspace load did not advance revision: initial=%d loaded=%d", initial, loaded)
	}

	manager.LoadWorkspaceConfig("repo", repoDir)
	if got := manager.Revision(); got != loaded {
		t.Fatalf("unchanged workspace load advanced revision: got=%d want=%d", got, loaded)
	}

	writeManagerRevisionTestFile(t, workspacePath, "workspace: second\n")
	manager.LoadWorkspaceConfig("repo", repoDir)
	changed := manager.Revision()
	if changed <= loaded {
		t.Fatalf("changed workspace load did not advance revision: loaded=%d changed=%d", loaded, changed)
	}

	roster := manager.Global()
	entry := RepoEntry{Path: repoDir, Name: "repo"}
	if err := roster.AddRepo(entry); err != nil {
		t.Fatal(err)
	}
	added := manager.Revision()
	if added <= changed || manager.Global() != roster {
		t.Fatalf("in-place add did not advance revision: changed=%d added=%d", changed, added)
	}
	if err := roster.AddRepo(entry); err != nil {
		t.Fatal(err)
	}
	if got := manager.Revision(); got != added {
		t.Fatalf("duplicate add advanced revision: got=%d want=%d", got, added)
	}
	if err := manager.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	reloaded := manager.Revision()
	if reloaded <= added {
		t.Fatalf("reload did not advance revision: added=%d reloaded=%d", added, reloaded)
	}
	if err := roster.RemoveRepo(repoDir); err != nil {
		t.Fatal(err)
	}
	if got := manager.Revision(); got != reloaded {
		t.Fatalf("retired roster changed the live revision: got=%d want=%d", got, reloaded)
	}
	if err := manager.Global().AddRepo(entry); err != nil {
		t.Fatal(err)
	}
	live := manager.Global()
	added = manager.Revision()
	if added <= reloaded {
		t.Fatalf("replacement roster is not wired to revision: reloaded=%d got=%d", reloaded, added)
	}
	if err := live.RemoveRepo(repoDir); err != nil {
		t.Fatal(err)
	}
	if got := manager.Revision(); got <= added {
		t.Fatalf("live removal did not advance revision: added=%d removed=%d", added, got)
	}
	if err := live.AddRepo(entry); err != nil {
		t.Fatal(err)
	}
	added = manager.Revision()
	if removed, err := live.RemoveRepoAndSaveIfPresent(repoDir); err != nil || !removed {
		t.Fatalf("durable live removal: removed=%t err=%v", removed, err)
	}
	if got := manager.Revision(); got <= added {
		t.Fatalf("durable live removal did not advance revision: added=%d removed=%d", added, got)
	}
}

func writeManagerRevisionTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
