package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/parser"
)

func TestGoBuiltinShadowParseGate(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		parse        bool
	}{
		{"plain call", "func f(xs []int) int { return len(xs) }", false},
		{"spaced call", "func f(xs []int) int { return len \t(xs) }", false},
		{"substring", "func f(xs []int) int { lenx := 0; return len(xs) + lenx }", false},
		{"unicode identifier", "func f(xs []int) int { αlen := 0; return len(xs) + αlen }", false},
		{"binding of uncalled name", "func f(xs []int) int { cap := 0; return len(xs) + cap }", false},
		{"short declaration", "func f(xs []int) int { len := Count; return len(xs) }", true},
		{"parameter", "func f(len int) { len() }", true},
		{"same-file function", "func hook() {}; func f() { hook() }", false},
		{"selector", "func f() { obj.hook(); hook() }", false},
		{"ordinary callback", "func f(hook func()) { hook() }", true},
		{"var", "func f() { var len func(); len() }", true},
		// A name followed by '(' isn't necessarily a call: Go allows a
		// parenthesized type in a parameter or variable declaration.
		{"parenthesized type", "func f(len (func())) { len() }", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte("package p\n" + tc.source + "\n")
			extractor := NewGoExtractor()
			tree, err := parser.ParseFile(src, extractor.lang)
			require.NoError(t, err)
			defer tree.Close()
			var calls []goDeferredCall
			parser.EachMatch(extractor.qAll, tree.RootNode(), src, func(m parser.QueryResult) {
				if expr := m.Captures["call.expr"]; expr != nil {
					calls = append(calls, goDeferredCall{callName: m.Captures["call.name"].Text, callNode: expr.Node})
				}
			})
			require.NotEmpty(t, calls)
			aliases := goLocalCallAliases(src, calls)
			if !tc.parse {
				// The parser returns a non-nil map even when nothing binds.
				require.Nil(t, aliases, "the second parse should be skipped")
				return
			}
			require.Contains(t, aliases, calls[0].callNode.StartByte(), "the shadow must reach lexical analysis")
		})
	}
}
