package persistence

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/pathkey"
)

// AuthoredPaths is the D33 layout. Resolving it grants no open or write authority.
type AuthoredPaths struct {
	DataDir   string
	Root      string
	DB        string
	DropTmp   string
	DropNew   string
	DropBad   string
	Selection string
}

// ResolveAuthoredPaths computes the layout under dataDir without creating it.
// Writers pass platform.DataDir(); read-only report selection may pass its DIR.
func ResolveAuthoredPaths(dataDir string) (AuthoredPaths, error) {
	canonicalDataDir, err := canonicalAuthoredPath(dataDir)
	if err != nil {
		return AuthoredPaths{}, err
	}
	root, err := canonicalAuthoredPath(filepath.Join(canonicalDataDir, "authored"))
	if err != nil {
		return AuthoredPaths{}, err
	}
	paths := AuthoredPaths{DataDir: canonicalDataDir, Root: root}
	children := []*string{&paths.DB, &paths.DropTmp, &paths.DropNew, &paths.DropBad, &paths.Selection}
	names := []string{"db", filepath.Join("drops", "tmp"), filepath.Join("drops", "new"), filepath.Join("drops", "bad"), "selection.json"}
	for i, name := range names {
		child, err := canonicalAuthoredPath(filepath.Join(root, name))
		if err != nil {
			return AuthoredPaths{}, err
		}
		rel, err := filepath.Rel(root, child)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return AuthoredPaths{}, fmt.Errorf("persistence: authored path %q escapes root %q", child, root)
		}
		for _, previous := range children[:i] {
			if pathkey.HasPathPrefix(child, *previous) || pathkey.HasPathPrefix(*previous, child) {
				return AuthoredPaths{}, fmt.Errorf("persistence: authored paths overlap: %q and %q", *previous, child)
			}
		}
		*children[i] = child
	}
	return paths, nil
}

// Unlike CanonicalPath's offline-routing fallback, an authored ownership path
// must preserve permission, broken-link and non-directory errors.
func canonicalAuthoredPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("persistence: absolute authored path: %w", err)
	}
	current := abs
	var missing []string
	for {
		_, err := os.Lstat(current)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", fmt.Errorf("persistence: resolve authored path %q: %w", current, err)
			}
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return pathkey.NormalizeVolume(filepath.Clean(resolved)), nil
		}
		if !os.IsNotExist(err) {
			return "", fmt.Errorf("persistence: inspect authored path %q: %w", current, err)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("persistence: inspect authored root %q: %w", current, err)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}
