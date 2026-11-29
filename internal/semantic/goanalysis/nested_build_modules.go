package goanalysis

import (
	"context"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/modfile"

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

// nestedBuildModules maps the absolute directory of each nested module the
// load directory's build includes to the prefix that names its packages from
// the load directory: "./dir" for a go.work member, the module path for a
// replace target.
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

// findNestedBuildModules reads the load directory's go.work (unless GOWORK
// disables it) or else its go.mod, and returns the nested modules the build
// includes. overlay is the committed-tree overlay (nil for the working copy);
// env is the go command's environment (nil means the process's). A manifest
// that cannot be read or parsed contributes nothing: the load itself then
// reports the error.
func findNestedBuildModules(loadDir string, overlay map[string][]byte, env []string) nestedBuildModules {
	modules := nestedBuildModules{}
	required := map[string]map[string]bool{} // module path -> required versions
	type replaceIn struct {
		dir     string
		replace *modfile.Replace
	}
	var replaces []replaceIn
	addModule := func(dir string) {
		file := parseGoMod(filepath.Join(dir, "go.mod"), overlay)
		if file == nil {
			return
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
	}
	if work := goWorkInEffect(loadDir, env); work != "" {
		data, err := readGoManifest(work, overlay)
		if err != nil {
			return modules
		}
		wf, err := modfile.ParseWork(work, data, nil)
		if err != nil {
			return modules
		}
		for _, use := range wf.Use {
			dir := manifestDir(loadDir, use.Path)
			addModule(dir)
			if rel := relativePath(dir, loadDir); rel != "" && rel != "." {
				modules[dir] = "./" + rel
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
	} else {
		addModule(loadDir)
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
		dir := manifestDir(in.dir, rep.New.Path)
		rel := relativePath(dir, loadDir)
		if rel == "" || rel == "." || !fileExists(filepath.Join(dir, "go.mod")) {
			continue
		}
		if _, member := modules[dir]; !member {
			modules[dir] = rep.Old.Path
		}
	}
	return modules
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
// reads it, or "".
func goWorkInEffect(loadDir string, env []string) string {
	work := filepath.Join(loadDir, "go.work")
	gowork, set := envLookup(env, "GOWORK")
	switch {
	case gowork == "off":
		return ""
	case set && gowork != "" && filepath.Clean(gowork) != work:
		return "" // another workspace file decides the build
	case !fileExists(work):
		return ""
	}
	return work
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

// nestedModuleDirs returns every directory below loadDir that holds a go.mod,
// skipping what "./..." skips (testdata, vendor, "_" and "." prefixed
// directories).
func nestedModuleDirs(loadDir string) []string {
	var dirs []string
	_ = filepath.WalkDir(loadDir, func(p string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || p == loadDir {
			return nil
		}
		if goToolIgnoredSegment(path.Base(filepath.ToSlash(p))) {
			return filepath.SkipDir
		}
		if fileExists(filepath.Join(p, "go.mod")) {
			dirs = append(dirs, p)
		}
		return nil
	})
	return dirs
}

// wholeModulePatterns returns the patterns of a whole-module load from
// loadDir: "./..." plus every package of the nested modules the build
// includes. It records how many nested modules the load includes and skips
// on compiler.
func wholeModulePatterns(ctx context.Context, loadDir string, compiler *semantic.CompilerLoadStats) []string {
	modules := findNestedBuildModules(loadDir, committedOverlay(ctx), committedEnv(ctx))
	compiler.NestedModulesLoaded, compiler.NestedModulesSkipped = len(modules), 0
	for _, dir := range nestedModuleDirs(loadDir) {
		if _, ok := modules[dir]; !ok {
			compiler.NestedModulesSkipped++
		}
	}
	return append([]string{"./..."}, modules.patterns()...)
}

// formerExternalID returns the external node ID a pass before nested modules
// loaded gave obj, when obj belongs to a root package of a module outside the
// main module: a replace target the build includes, which loaded only as a
// dependency then. It returns "" for every other object, and without an
// externals index (projection tests pass none).
func formerExternalID(externals *externalsAttribution, obj types.Object) string {
	if externals == nil || obj.Pkg() == nil {
		return ""
	}
	pkg := externals.pkgByPath[obj.Pkg().Path()]
	if pkg == nil || pkg.Module == nil || pkg.Module.Main {
		return ""
	}
	return externalNodeID(obj.Pkg().Path(), obj)
}
