package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestR52ClosureAttributionActualJoins(t *testing.T) {
	// Run the same inputs with and without attribution. Duplicate votes are
	// not duplicate hits, but different cohorts for the same triple are.
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			if enabled {
				t.Setenv(r52ClosureEnv, "1")
			} else {
				t.Setenv(r52ClosureEnv, "")
			}
			trace := r52ClosureAttributionFromEnv()
			require.Equal(t, enabled, trace != nil)
			ctx := t.Context()
			b := newBuild(t, FullProfile)
			keep := func(string) (bool, error) { return true, nil }
			for _, p := range [][2]string{{"a.go", "go"}, {"control.go", "go"}, {"hold.json", "json"}, {"hold.yaml", "yaml"}} {
				file, language := p[0], p[1]
				n := &graph.Node{ID: file, FilePath: file, Name: file, Kind: graph.KindFile, Language: language}
				facts := ParseFacts{File: graph.FileMetaRow{FilePath: file, NodeCount: 1}, EffectiveLanguage: language, Nodes: []*graph.Node{n}}
				if language == "go" {
					require.NoError(t, b.AddParsedFileSelected("", facts, keep, true))
				} else {
					require.NoError(t, b.AddRebuildDeferredFile("", facts, keep))
				}
			}
			deferred := []string{"json", "yaml"}
			rules := RebuildRelationClosureRules{Node: func(n *graph.Node, _ bool, emit RebuildRelationClosureEmit) error {
				if n.FilePath == "control.go" {
					return emit(RebuildRelationName, "unmatched")
				}
				for _, token := range []string{"candidate\x00query", "candidate\x00query", "alternate\x00query"} {
					if err := emit(RebuildRelationName, token); err != nil {
						return err
					}
				}
				if n.FilePath == "hold.yaml" {
					return nil
				}
				return emit(RebuildRelationPath, "path:query")
			}}
			var stats RebuildRelationClosureStats
			err := b.withWrites(func() error { return b.markRebuildRelationClosures(ctx, deferred, rules, &stats, trace) })
			require.NoError(t, err)
			require.EqualValues(t, 4, stats.Name)
			require.EqualValues(t, 1, stats.Path)
			require.Zero(t, stats.Pass)
			require.Zero(t, stats.GuardReexport)
			if enabled {
				var output bytes.Buffer
				require.NoError(t, trace.emit(&output, stats, nil))
				lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
				require.Len(t, lines, 6)
				var got []r52ClosureHit
				var body bytes.Buffer
				for _, line := range lines[:5] {
					raw, ok := strings.CutPrefix(line, r52ClosureHitPrefix)
					require.True(t, ok)
					body.WriteString(raw + "\n")
					var hit r52ClosureHit
					require.NoError(t, json.Unmarshal([]byte(raw), &hit))
					got = append(got, hit)
				}
				j := r52ClosureTriple{"a.go", "go", "json"}
				y := r52ClosureTriple{"a.go", "go", "yaml"}
				require.ElementsMatch(t, []r52ClosureHit{
					{"name", "candidate\x00query", j}, {"name", "candidate\x00query", y},
					{"name", "alternate\x00query", j}, {"name", "alternate\x00query", y},
					{"path", "path:query", j},
				}, got)
				summary, ok := strings.CutPrefix(lines[5], r52ClosureEndPrefix)
				require.True(t, ok)
				require.JSONEq(t, fmt.Sprintf(`{"complete":true,"hits_by_route":{"name":4,"path":1,"pass":0,"guard":0},"rows":5,"triples":2,"bytes":%d,"sha256":"%x"}`,
					body.Len(), sha256.Sum256(body.Bytes())), summary)
			}
			for _, col := range []byte{rebuildClosureColumn, rebuildClosureBridgeColumn, rebuildClosurePropagatedColumn, rebuildClosureExpansionColumn, rebuildClosureReexportColumn, rebuildClosureImportColumn} {
				present, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey(col, nil))
				require.NoError(t, err)
				require.False(t, present)
			}
			require.NoError(t, b.IsolateRebuildLinks(ctx))
			require.NoError(t, b.FinishRebuildRelationClosures(ctx))
			require.NoError(t, b.RestoreRebuildDeclarations(ctx))
			require.NoError(t, b.CheckRebuildIsolationCoverage(deferred))
			coverage, err := b.prepareIsolationScopes(ctx)
			require.NoError(t, err)
			require.Equal(t, []RebuildIsolationDependency{{"go", "json"}, {"go", "yaml"}}, coverage.IsolationDependencies)
			var scopes []RebuildIsolationAffectedScope
			require.NoError(t, pendingVisit(ctx, b.pending, []byte{familyIsolation}, func(r row) error {
				v, err := decodeIsolationScope(r.key, r.value)
				scopes = append(scopes, v)
				return err
			}))
			require.Equal(t, []RebuildIsolationAffectedScope{
				{FilePath: "a.go", SupportedLanguage: "go", DeferredLanguage: "json", Cause: "held-scope", Count: 1},
				{FilePath: "a.go", SupportedLanguage: "go", DeferredLanguage: "yaml", Cause: "held-scope", Count: 1},
			}, scopes)
		})
	}
}

func TestR52ClosureAttributionRejectsIncomplete(t *testing.T) {
	const expected = `{"complete":false,"reason":%q,"hits_by_route":{"name":2,"path":0,"pass":0,"guard":0},"rows":0,"triples":0,"bytes":0}`
	for _, tc := range []struct {
		name, token, reason string
		fill                int
	}{
		{name: "absent", reason: "missing, overlong, or non-UTF-8 join field"},
		{name: "invalid UTF-8", token: "\xff", reason: "missing, overlong, or non-UTF-8 join field"},
		{name: "overlong", token: strings.Repeat("x", r52ClosureFieldLimit+1), reason: "missing, overlong, or non-UTF-8 join field"},
		{name: "over byte cap", token: "valid", fill: r52ClosureByteLimit, reason: "join encoding failed or byte cap exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := r52ClosureAttribution{triples: make(map[r52ClosureTriple]struct{})}
			triple := r52ClosureTriple{"a.go", "go", "json"}
			trace.hit(RebuildRelationName, []byte("initial"), triple)
			trace.rows.WriteString(strings.Repeat("x", tc.fill))
			trace.hit(RebuildRelationName, []byte(tc.token), triple)
			var out bytes.Buffer
			require.NoError(t, trace.emit(&out, RebuildRelationClosureStats{Name: 2}, nil))
			raw, ok := strings.CutPrefix(out.String(), r52ClosureEndPrefix)
			require.True(t, ok, "never emit a partial join stream")
			require.JSONEq(t, fmt.Sprintf(expected, tc.reason), raw)
		})
	}
}
