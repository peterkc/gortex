package indexer

import (
	"errors"
	"path"
	"strings"

	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/pathkey"
)

// callAliasSubstitution requires coverage of both names at every directory on
// the caller's ancestry. A present no-scope config is still a competing file.
func (rows rebuildTSAliasConfigs) callAliasSubstitution(caller, spec string) string {
	root := rows["tsconfig.json"]
	if !root.Present || root.Config == nil {
		return ""
	}
	for dir := path.Dir(caller); ; dir = path.Dir(dir) {
		if tsalias.SkipDirName(path.Base(dir)) {
			return ""
		}
		for _, name := range [...]string{"jsconfig.json", "tsconfig.json"} {
			key := path.Join(dir, name)
			if key != "tsconfig.json" {
				if row, ok := rows[key]; !ok || row.Present {
					return ""
				}
			}
		}
		if dir == "." {
			return root.CallAliases.Substitution(spec)
		}
	}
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
			var unproved rebuildNamespaceNoAnswer
			if errors.As(err, &unproved) || errors.Is(err, errRebuildResolverInputDenied) {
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
