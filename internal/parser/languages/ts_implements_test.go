package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/tsfacts"
)

func TestTSImplementsDeclarationGuards(t *testing.T) {
	const noModuleSyntax = `class Owner { run(): void {} }`
	for _, tc := range []struct {
		name, ext, source string
		proved            bool
	}{
		{"implements_clause", ".ts", `export class Owner implements Other { run(): void {} }`, true},
		{"extends_clause", ".ts", `export class Owner extends Base implements Other { run(): void {} }`, false},
		{"plain_constructor", ".ts", `export class Owner { constructor(run: string) {} run(): void {} }`, true},
		{"parameter_property", ".ts", `export class Owner { constructor(public run: string) {} run(): void {} }`, false},
		{"nested_class", ".ts", `export {}; function wrap() { class Owner { run(): void {} } }`, false},
		{"nested_export_is_not_a_module", ".ts", `namespace N { export const member = 1 } class Owner { run(): void {} }`, false},
		{"mts_without_import_or_export", ".mts", noModuleSyntax, true},
		{"cts_without_import_or_export", ".cts", noModuleSyntax, true},
		{"ts_without_import_or_export", ".ts", noModuleSyntax, false},
		{"tsx_without_import_or_export", ".tsx", noModuleSyntax, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NewTypeScriptExtractor().Extract("owner"+tc.ext, []byte(tc.source))
			require.NoError(t, err)
			require.Zero(t, result.ParseErrors)
			for _, n := range result.Nodes {
				if n.Kind == graph.KindType && n.Name == "Owner" {
					if tc.proved {
						require.Equal(t, map[string]any{"run": "v"}, n.Meta[tsfacts.ImplementsMethods])
					} else {
						require.NotContains(t, n.Meta, tsfacts.ImplementsMethods)
					}
					return
				}
			}
			require.FailNow(t, "extraction must emit the class even when it cannot prove the method set")
		})
	}
}

func TestTSImplementsDeclarationFileModuleSyntax(t *testing.T) {
	const declaration = `interface Contract { run(): void }`
	for _, tc := range []struct {
		name, ext, source string
		proved            bool
	}{
		{"d_mts_without_import_or_export", ".d.mts", declaration, false},
		{"d_cts_without_import_or_export", ".d.cts", declaration, false},
		{"d_ts_without_import_or_export", ".d.ts", declaration, false},
		{"uppercase_d_mts_without_import_or_export", ".D.MTS", declaration, false},
		{"d_mts_with_export", ".d.mts", declaration + `; export {}`, true},
		{"uppercase_mts_without_import_or_export", ".MTS", declaration, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NewTypeScriptExtractor().Extract("contract"+tc.ext, []byte(tc.source))
			require.NoError(t, err)
			require.Zero(t, result.ParseErrors)
			for _, n := range result.Nodes {
				if n.Kind == graph.KindInterface && n.Name == "Contract" {
					if tc.proved {
						require.Equal(t, map[string]any{"run": "v"}, n.Meta[tsfacts.ImplementsMethods])
					} else {
						require.NotContains(t, n.Meta, tsfacts.ImplementsMethods)
					}
					return
				}
			}
			require.FailNow(t, "extraction must emit the interface even when it cannot prove the method set")
		})
	}
}
