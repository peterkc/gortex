package persistence

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestAuthoredOwnerPathsResolveMissingParentsWithoutCreating(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "missing", "data")
	paths, err := ResolveAuthoredPaths(data)
	if err != nil {
		t.Fatal(err)
	}
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(canonicalBase, "missing", "data", "authored")
	want := AuthoredPaths{DataDir: filepath.Dir(root), Root: root, DB: filepath.Join(root, "db"), DropTmp: filepath.Join(root, "drops", "tmp"), DropNew: filepath.Join(root, "drops", "new"), DropBad: filepath.Join(root, "drops", "bad"), Selection: filepath.Join(root, "selection.json")}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths=%+v, want %+v", paths, want)
	}
	if _, err := os.Stat(filepath.Join(base, "missing")); !os.IsNotExist(err) {
		t.Fatalf("resolver created data: %v", err)
	}
}

func TestAuthoredOwnerPathsResolveExistingParentAlias(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	first, err := ResolveAuthoredPaths(filepath.Join(real, "data"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := ResolveAuthoredPaths(filepath.Join(alias, "data"))
	if err != nil || first != second {
		t.Fatalf("alias=%+v canonical=%+v err=%v", second, first, err)
	}
}

func TestAuthoredOwnerPathsRejectEscapingAndOverlappingChildren(t *testing.T) {
	for _, target := range []string{"outside", "nested", "same-root"} {
		t.Run(target, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "authored")
			if err := os.MkdirAll(filepath.Join(root, "drops", "new"), 0o700); err != nil {
				t.Fatal(err)
			}
			destination := t.TempDir()
			if target == "nested" {
				destination = filepath.Join(root, "drops", "new")
			}
			if target == "same-root" {
				destination = root
			}
			if err := os.Symlink(destination, filepath.Join(root, "db")); err != nil {
				t.Skipf("symlink fixture unavailable: %v", err)
			}
			if _, err := ResolveAuthoredPaths(base); err == nil {
				t.Fatal("accepted redirected owned child")
			}
			if entries, err := os.ReadDir(destination); err != nil || len(entries) != 0 && target != "same-root" {
				t.Fatalf("resolver changed destination: %v %v", entries, err)
			}
		})
	}
}

func TestAuthoredOwnerPathsRetainFilesystemErrors(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "file-parent", true: "broken-link"}[broken], func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "authored")
			if broken {
				if err := os.Symlink(filepath.Join(base, "absent"), root); err != nil {
					t.Skipf("symlink fixture unavailable: %v", err)
				}
			} else if err := os.WriteFile(root, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := ResolveAuthoredPaths(base); err == nil {
				t.Fatal("filesystem failure became a usable path")
			}
		})
	}
}
