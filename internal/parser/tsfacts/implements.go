// Package tsfacts defines the TypeScript declaration facts shared by the
// extractor and the structural implements passes.
package tsfacts

import (
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// ImplementsMethods holds method names mapped to ordered primitive tags, with
// the return tag last. Its presence on an interface means the full interface
// is known. On a class it lists only proved direct public instance methods.
const ImplementsMethods = "ts_implements_methods_v1"

func IsTypeScriptPath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ts", ".tsx", ".mts", ".cts":
		return true
	}
	return false
}

// ModuleByExtension reports whether the extension makes a TypeScript file a
// module under default module detection. Declaration files need module syntax.
func ModuleByExtension(path string) bool {
	path = strings.ToLower(path)
	switch ext := filepath.Ext(path); ext {
	case ".mts", ".cts":
		return !strings.HasSuffix(path, ".d"+ext)
	}
	return false
}

func InvolvesTypeScript(n *graph.Node) bool {
	return n.Language == "typescript" || IsTypeScriptPath(n.FilePath)
}

func Declaration(n *graph.Node) bool {
	return (n.Kind == graph.KindInterface || n.Kind == graph.KindType) && InvolvesTypeScript(n)
}

// MethodSetMatches checks the TypeScript proof after the legacy name prefilter.
func MethodSetMatches(owner, iface *graph.Node) bool {
	if owner.Kind != graph.KindType || iface.Kind != graph.KindInterface ||
		owner.Language != "typescript" || iface.Language != "typescript" ||
		!IsTypeScriptPath(owner.FilePath) || !IsTypeScriptPath(iface.FilePath) {
		return false
	}
	// Both stores can hold the same fact: use the metadata shape both decode.
	have, _ := owner.Meta[ImplementsMethods].(map[string]any)
	need, _ := iface.Meta[ImplementsMethods].(map[string]any)
	if len(need) == 0 {
		return false
	}
	for name, raw := range need {
		sig, _ := raw.(string)
		if sig == "" || have[name] != sig {
			return false
		}
	}
	return true
}
