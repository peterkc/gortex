package goanalysis

import (
	"context"
	"go/types"
	"go/version"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.uber.org/zap"
	"golang.org/x/mod/modfile"

	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/semantic"
)

// Nested modules the main module's build includes.
//
// "./..." from the load directory stops at every directory below it that
// holds its own go.mod, in workspace mode too. A nested module can still be
// part of the main module's build: a local replace target of a module the
// build requires, or a use member of the go.work at the load directory. Its
// packages then load as extra roots of the same program, under the main
// build list, so the full and the partial pass type-check them the same way
// and their objects share one universe with the main module's. A nested
// module outside the build list is not loaded by either pass.
//
// The build list is read from the manifests, not computed. Known limits:
//   - required versions are the go.mod require lines, not the versions
//     minimal version selection (or workspace MVS) picks, so a versioned
//     replace matches only the version a manifest names;
//   - only a go.work at the load directory is read: with GOWORK unset or
//     "auto" the go command also finds one in a parent directory, and a
//     GOWORK or GOFLAGS set with `go env -w` is not seen;
//   - GOFLAGS=-modfile is not honored: the load directory's go.mod is read.
//
// internal/indexer/go_module_replacements.go reads go.mod replaces too. It
// stays separate: it maps replaces of every tracked repository onto tracked
// directories for the resolver, from the working copy only, while this reader
// follows the go command's view of one load directory (go.work, GOWORK,
// GOFLAGS, vendor mode and a committed pass's overlay).

// nestedBuildModules maps the absolute directory of each nested module the
// load directory's build includes, spelled below the load directory as the
// caller spells it, to the prefix that names its packages from the load
// directory: "./dir" for a go.work member, the module path for a replace
// target.
type nestedBuildModules map[string]string

// patternFor returns the go/packages pattern of the package in the absolute
// directory pkgDir of the nested module at moduleDir, from loadDir.
func (m nestedBuildModules) patternFor(loadDir, moduleDir, pkgDir string) string {
	prefix := m[moduleDir]
	if strings.HasPrefix(prefix, "./") {
		return "./" + relativePath(pkgDir, loadDir)
	}
	if rel := relativePath(pkgDir, moduleDir); rel != "." {
		return prefix + "/" + rel
	}
	return prefix
}

// patterns returns the patterns of every package of the nested modules,
// sorted by directory.
func (m nestedBuildModules) patterns() []string {
	dirs := make([]string, 0, len(m))
	for dir := range m {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	patterns := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		patterns = append(patterns, m[dir]+"/...")
	}
	return patterns
}

// ownsPackage reports whether importPath is a package of one of the replace
// targets. (A go.work member's packages belong to a main module.)
func (m nestedBuildModules) ownsPackage(importPath string) bool {
	for _, prefix := range m {
		if !strings.HasPrefix(prefix, "./") && mainModulePackage(importPath, prefix) {
			return true
		}
	}
	return false
}

// hasBelow reports whether one of the modules lies below the absolute
// directory dir.
func (m nestedBuildModules) hasBelow(dir string) bool {
	for module := range m {
		if rel := relativePath(module, dir); rel != "" && rel != "." {
			return true
		}
	}
	return false
}

// contains reports whether the absolute directory dir lies in one of the
// modules, below loadDir.
func (m nestedBuildModules) contains(loadDir, dir string) bool {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if rel := relativePath(d, loadDir); rel == "" || rel == "." {
			return false
		}
		if _, ok := m[d]; ok {
			return true
		}
	}
}

// findNestedBuildModules reads the load directory's go.work (unless GOWORK
// disables it) or else its go.mod, and returns the nested modules the build
// includes. overlay is the committed-tree overlay (nil for the working copy);
// env is the go command's environment (nil means the process's). A manifest
// that cannot be read or parsed contributes nothing: the load itself then
// reports the error.
func findNestedBuildModules(loadDir string, overlay map[string][]byte, env []string) nestedBuildModules {
	modules := nestedBuildModules{}
	canonicalLoadDir := pathkey.CanonicalPath(loadDir)
	// below returns dir spelled under loadDir, or "" when dir is loadDir or
	// lies outside it. Both sides are canonical, so a path through a symlink
	// still names the directory it reaches.
	below := func(dir string) string {
		rel, err := filepath.Rel(canonicalLoadDir, pathkey.CanonicalPath(dir))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ""
		}
		return filepath.Join(loadDir, rel)
	}
	required := map[string]map[string]bool{} // module path -> required versions
	type replaceIn struct {
		dir     string
		replace *modfile.Replace
	}
	var replaces []replaceIn
	addModule := func(dir string) *modfile.File {
		file := parseGoMod(filepath.Join(dir, "go.mod"), overlay)
		if file == nil {
			return nil
		}
		for _, req := range file.Require {
			if required[req.Mod.Path] == nil {
				required[req.Mod.Path] = map[string]bool{}
			}
			required[req.Mod.Path][req.Mod.Version] = true
		}
		for _, rep := range file.Replace {
			replaces = append(replaces, replaceIn{dir, rep})
		}
		return file
	}
	// The go version that turns on vendor mode by default: 1.14 for a module,
	// 1.22 for a workspace.
	goVersion, vendorSince := "", "go1.14"
	if work := goWorkInEffect(loadDir, overlay, env); work != "" {
		data, err := readGoManifest(work, overlay)
		if err != nil {
			return modules
		}
		wf, err := modfile.ParseWork(work, data, nil)
		if err != nil {
			return modules
		}
		if wf.Go != nil {
			goVersion = wf.Go.Version
		}
		vendorSince = "go1.22"
		for _, use := range wf.Use {
			dir := manifestDir(loadDir, use.Path)
			addModule(dir)
			if key := below(dir); key != "" {
				modules[key] = "./" + filepath.ToSlash(relativePath(key, loadDir))
			}
		}
		// A go.work replace wins over the members' replaces of the same module.
		handled := map[string]bool{}
		workReplaces := make([]replaceIn, 0, len(wf.Replace)+len(replaces))
		for _, rep := range wf.Replace {
			handled[rep.Old.Path] = true
			workReplaces = append(workReplaces, replaceIn{loadDir, rep})
		}
		for _, rep := range replaces {
			if !handled[rep.replace.Old.Path] {
				workReplaces = append(workReplaces, rep)
			}
		}
		replaces = workReplaces
	} else if file := addModule(loadDir); file != nil && file.Go != nil {
		goVersion = file.Go.Version
	}
	// In vendor mode the build reads replaced modules from vendor/, so no
	// replace target directory is part of it.
	if vendorMode(loadDir, goVersion, vendorSince, overlay, env) {
		return modules
	}
	// A versioned replace of a required version wins over the module's
	// versionless replace.
	versioned := map[string]bool{}
	for _, in := range replaces {
		if rep := in.replace; rep.Old.Version != "" && required[rep.Old.Path][rep.Old.Version] {
			versioned[rep.Old.Path] = true
		}
	}
	for _, in := range replaces {
		rep := in.replace
		if rep.New.Version != "" || !modfile.IsDirectoryPath(rep.New.Path) {
			continue
		}
		versions := required[rep.Old.Path]
		if len(versions) == 0 || (rep.Old.Version != "" && !versions[rep.Old.Version]) {
			continue // not in the build list
		}
		if rep.Old.Version == "" && versioned[rep.Old.Path] {
			continue
		}
		dir := manifestDir(in.dir, rep.New.Path)
		key := below(dir)
		if key == "" || ignoredBelow(key, loadDir) || !manifestExists(filepath.Join(dir, "go.mod"), overlay) {
			continue
		}
		if _, member := modules[key]; !member {
			modules[key] = rep.Old.Path
		}
	}
	return modules
}

// ignoredBelow reports whether the directory dir below loadDir lies under a
// directory "./..." ignores (testdata, vendor, "_" or "." prefixed). A
// replace target there is left out of the build: no checkout pass loads its
// files, so loading it on the full and partial passes would make their edges
// differ. A go.work member there stays: the go command loads it by its
// directory pattern.
func ignoredBelow(dir, loadDir string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(relativePath(dir, loadDir)), "/") {
		if goToolIgnoredSegment(segment) {
			return true
		}
	}
	return false
}

// manifestDir resolves a directory a go.mod or go.work names, relative to
// the manifest's directory base.
func manifestDir(base, dir string) string {
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Join(base, filepath.FromSlash(dir))
}

// goWorkInEffect returns the go.work file at loadDir when the go command
// reads it, or "". GOWORK "auto" is the same as unset.
func goWorkInEffect(loadDir string, overlay map[string][]byte, env []string) string {
	work := filepath.Join(loadDir, "go.work")
	gowork, set := envLookup(env, "GOWORK")
	switch {
	case gowork == "off":
		return ""
	case set && gowork != "" && gowork != "auto" && filepath.Clean(gowork) != work:
		return "" // another workspace file decides the build
	case !manifestExists(work, overlay):
		return ""
	}
	return work
}

// vendorMode reports whether the go command loads the build from vendor/:
// GOFLAGS names -mod=vendor, or names no -mod while the manifest's go version
// is at least since and vendor/modules.txt exists. The go command keys on the
// vendor directory; this reads its modules.txt, which a committed pass's
// overlay can hold and without which a vendored load fails.
func vendorMode(loadDir, goVersion, since string, overlay map[string][]byte, env []string) bool {
	mode := ""
	flags, _ := envLookup(env, "GOFLAGS")
	for _, flag := range strings.Fields(flags) {
		if value, ok := strings.CutPrefix(strings.TrimLeft(flag, "-"), "mod="); ok {
			mode = value
		}
	}
	if mode != "" {
		return mode == "vendor"
	}
	return goVersion != "" && version.Compare("go"+goVersion, since) >= 0 &&
		manifestExists(filepath.Join(loadDir, "vendor", "modules.txt"), overlay)
}

// envLookup returns the last value of key in env, or the process's value when
// env is nil, as the go command sees it.
func envLookup(env []string, key string) (string, bool) {
	if env == nil {
		return os.LookupEnv(key)
	}
	value, found := "", false
	for _, entry := range env {
		if name, v, ok := strings.Cut(entry, "="); ok && name == key {
			value, found = v, true
		}
	}
	return value, found
}

// manifestExists reports whether file exists for the load: in the overlay of
// a committed pass, else on disk.
func manifestExists(file string, overlay map[string][]byte) bool {
	if _, ok := overlay[file]; ok {
		return true
	}
	return fileExists(file)
}

func readGoManifest(file string, overlay map[string][]byte) ([]byte, error) {
	if data, ok := overlay[file]; ok {
		return data, nil
	}
	return os.ReadFile(file)
}

func parseGoMod(file string, overlay map[string][]byte) *modfile.File {
	data, err := readGoManifest(file, overlay)
	if err != nil {
		return nil
	}
	parsed, err := modfile.Parse(file, data, nil)
	if err != nil {
		return nil
	}
	return parsed
}

// nestedModuleDirs returns the directories below loadDir that hold a go.mod,
// skipping what "./..." skips (testdata, vendor, "_" and "." prefixed
// directories) and the trees moduleProbeSkippedDirs names. It does not
// descend into a module it found unless one of build lies below it. It visits
// at most moduleProbeBudget directories; truncated reports that it stopped
// early.
func nestedModuleDirs(loadDir string, build nestedBuildModules) (dirs []string, truncated bool) {
	budget := moduleProbeBudget
	_ = filepath.WalkDir(loadDir, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || p == loadDir {
			return nil
		}
		if _, skip := moduleProbeSkippedDirs[entry.Name()]; skip || goToolIgnoredSegment(entry.Name()) {
			return filepath.SkipDir
		}
		if budget <= 0 {
			truncated = true
			return filepath.SkipAll
		}
		budget--
		if fileExists(filepath.Join(p, "go.mod")) {
			dirs = append(dirs, p)
			if !build.hasBelow(p) {
				return filepath.SkipDir
			}
		}
		return nil
	})
	return dirs, truncated
}

// wholeModulePatterns returns the patterns of a whole-module load from
// loadDir: "./..." plus every package of the nested modules the build
// includes. It records how many nested modules the load includes and skips
// on compiler.
func wholeModulePatterns(ctx context.Context, loadDir string, compiler *semantic.CompilerLoadStats, logger *zap.Logger) []string {
	modules := findNestedBuildModules(loadDir, committedOverlay(ctx), committedEnv(ctx))
	compiler.NestedModulesLoaded, compiler.NestedModulesSkipped = len(modules), 0
	dirs, truncated := nestedModuleDirs(loadDir, modules)
	for _, dir := range dirs {
		if _, ok := modules[dir]; !ok {
			compiler.NestedModulesSkipped++
		}
	}
	if truncated && logger != nil {
		logger.Debug("go-types: nested module count truncated; skipped modules are undercounted",
			zap.String("module_dir", loadDir),
			zap.Int("directory_budget", moduleProbeBudget))
	}
	return append([]string{"./..."}, modules.patterns()...)
}

// formerExternalID returns the external node ID a pass before nested modules
// loaded gave obj, when obj belongs to a package of a module outside the main
// module: a replace target the build includes. That pass loaded the package
// only as a dependency, as a handle-rooted checkout pass still does; a full
// pass now loads it as a root. It returns "" for every other object, and
// without an externals index (projection tests pass none).
func formerExternalID(externals *externalsAttribution, obj types.Object) string {
	if externals == nil || obj.Pkg() == nil {
		return ""
	}
	pkg := externals.pkgByPath[obj.Pkg().Path()]
	if pkg == nil || pkg.Module == nil || pkg.Module.Main {
		return ""
	}
	return externals.externalNodeID(obj.Pkg().Path(), obj)
}
