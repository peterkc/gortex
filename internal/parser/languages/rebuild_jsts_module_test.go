package languages

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

func TestRebuildJSTSModuleCaptureBeyondPerBindingCap(t *testing.T) {
	var names []string
	for i := 0; i <= jsImportBindingCap; i++ {
		names = append(names, fmt.Sprintf("F%d", i))
	}
	last := names[len(names)-1]
	src := "import { " + strings.Join(names, ", ") + " } from './many';\n" + last + "();"
	result, err := parser.Extract(NewTypeScriptExtractor(), "use.ts", []byte(src), parser.ExtractionOptions{CaptureJSTSImportFacts: true})
	require.NoError(t, err)
	defer result.ReleaseTree()
	var calls []*graph.Edge
	for _, e := range result.Edges {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e)
		}
	}
	require.Len(t, calls, 1)
	require.Equal(t, []string{"import", "./many", last, ""}, calls[0].Meta[graph.RebuildJSTSCallMeta])
}

func TestRebuildJSTSModuleCaptureLexicalShadowAndDuplicate(t *testing.T) {
	src := "import { F } from './f';\nF(); ((F: () => void) => { F(); })(() => {});"
	ext := NewTypeScriptExtractor()
	lang, _ := ext.grammarFor("use.ts")
	tree, err := parser.ParseFile([]byte(src), lang)
	require.NoError(t, err)
	defer tree.Close()
	root := tree.RootNode()
	capture := collectRebuildJSTSModule(root, []byte(src), "typescript", nil)
	var calls []*graph.Edge
	walkNodes(root, func(n *sitter.Node) {
		if n.Type() != "call_expression" || n.ChildByFieldName("function") == nil || n.ChildByFieldName("function").Content([]byte(src)) != "F" {
			return
		}
		e := &graph.Edge{From: "use.ts", FilePath: "use.ts", To: "unresolved::F", Kind: graph.EdgeCalls, Line: 2}
		capture.stamp(e, n)
		calls = append(calls, e)
	})
	require.Len(t, calls, 2)
	for _, e := range calls {
		require.Equal(t, []string{"unknown", "", "", ""}, e.Meta[graph.RebuildJSTSCallMeta])
	}
}
