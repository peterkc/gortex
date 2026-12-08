package indexer

import (
	"errors"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/pathkey"
)

// callAliasSubstitution requires both the config facts and the spelling-aware
// namespace to prove one exact root tsconfig.json and no competing config.
func (rows rebuildTSAliasConfigs) callAliasSubstitution(caller, spec string, probe func(string) (bool, error)) (string, error) {
	root := rows["tsconfig.json"]
	if !root.Present || root.Config == nil {
		return "", nil
	}
	point := root.CallAliases.Substitution(spec)
	if point == "" {
		return "", nil
	}
	for dir := path.Dir(caller); ; dir = path.Dir(dir) {
		if tsalias.SkipDirName(path.Base(dir)) {
			return "", nil
		}
		for _, name := range [...]string{"jsconfig.json", "tsconfig.json"} {
			key := path.Join(dir, name)
			wantPresent := key == "tsconfig.json"
			if row, ok := rows[key]; !ok || row.Present != wantPresent {
				return "", nil
			}
			present, err := probe(key)
			if rebuildCallAliasUnproved(err) {
				return "", nil
			}
			if err != nil || present != wantPresent {
				return "", err
			}
		}
		if dir == "." {
			return point, nil
		}
	}
}

func rebuildCallAliasUnproved(err error) bool {
	var unproved rebuildNamespaceNoAnswer
	return errors.As(err, &unproved) || errors.Is(err, errRebuildResolverInputDenied)
}

// rebuildCallAliasFile proves an exact file point from the checked namespace.
// A rival counts even without a graph receipt (including held and declaration
// files). Never use the Native alias stem, which lost the written extension.
func rebuildCallAliasFile(point string, probe func(string) (bool, error)) (string, error) {
	ext := path.Ext(point)
	stem := strings.TrimSuffix(point, ext)
	switch ext {
	case "", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
	default:
		return "", nil
	}
	if strings.HasSuffix(stem, ".d") {
		return "", nil // a declaration is not a callable source point
	}
	var selected string
	for _, suffix := range [...]string{"", ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".d.ts", ".d.mts", ".d.cts", ".json",
		"/index.ts", "/index.tsx", "/index.mts", "/index.cts", "/index.js", "/index.jsx", "/index.mjs", "/index.cjs", "/index.d.ts", "/index.d.mts", "/index.d.cts", "/index.json", "/package.json"} {
		key := stem + suffix
		if !validRebuildNamespaceKey(key) {
			return "", nil
		}
		present, err := probe(key)
		if err != nil {
			if rebuildCallAliasUnproved(err) {
				return "", nil
			}
			return "", err
		}
		if !present {
			continue
		}
		selectable := ext != "" && key == point || ext == "" && (suffix == ".ts" || suffix == ".tsx" || suffix == ".js" || suffix == ".jsx")
		if selected != "" || !selectable {
			return "", nil
		}
		selected = key
	}
	return selected, nil
}

func rebuildCallAliasGraphPath(census *rebuildExtractorCensus, file string) string {
	graphPath := pathkey.Normalize(file)
	if census.originByGraphPath[graphPath] == file {
		switch census.byPath[file] {
		case "typescript", "javascript":
			return graphPath
		}
	}
	return ""
}

// The frozen stat probe compares exact bytes, regardless of the host's name
// equivalence. Refuse an alternate spelling at any component of a call proof.
// Fold ASCII only; a non-ASCII sibling makes that directory unproved instead
// of assuming Go's Unicode rules match the filesystem's normalization rules.
func (n *rebuildResolverNamespace) callAliasProbe() func(string) (bool, error) {
	spellings := make(map[string]string, len(n.entries))
	unknown := make(map[string]bool)
	nonASCII := func(r rune) bool { return r >= utf8.RuneSelf }
	for key := range n.entries {
		dir, name := path.Split(key)
		if strings.ContainsFunc(name, nonASCII) {
			unknown[path.Dir(key)] = true
			continue
		}
		folded := dir + strings.ToLower(name)
		if _, exists := spellings[folded]; exists {
			spellings[folded] = "" // more than one listed spelling
		} else {
			spellings[folded] = key
		}
	}
	return func(key string) (bool, error) {
		for p := key; p != "."; p = path.Dir(p) {
			dir, name := path.Split(p)
			parent := path.Dir(p)
			entry := n.entries[parent]
			if (parent == "." || entry.kind == rebuildNamespaceDirectory) && entry.close == rebuildNamespaceUnknown ||
				unknown[parent] || strings.ContainsFunc(name, nonASCII) {
				return false, rebuildNamespaceNoAnswer{}
			}
			if listed, ok := spellings[dir+strings.ToLower(name)]; ok && listed != p {
				return false, rebuildNamespaceNoAnswer{}
			}
		}
		return n.probeFile(key)
	}
}

// Only explicitly written source files can continue an alias-entered closure.
// In particular, we do not interpret package manifests or rootDirs fallback.
func rebuildCallAliasRelativePoint(caller, spec string) string {
	switch path.Ext(spec) {
	case ".ts", ".tsx", ".mts", ".cts":
		if point := path.Join(path.Dir(caller), spec); validRebuildNamespaceKey(point) {
			return point
		}
	}
	return ""
}
