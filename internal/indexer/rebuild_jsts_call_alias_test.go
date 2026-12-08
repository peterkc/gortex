package indexer

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/parser/tsalias"
)

func TestRebuildJSTSCallAliasReplay(t *testing.T) {
	const raw = `{"compilerOptions":{"paths":{"@lib/exact":["./lib/f.ts"]}}}`
	native, err := tsalias.ParseFrozenAliasConfig([]byte(raw))
	require.NoError(t, err)
	proof := tsalias.ParseFrozenCallAliases([]byte(raw))
	for _, tc := range []struct {
		name     string
		proof    *tsalias.FrozenCallAliases
		ancestry bool
		want     string
	}{
		{"v3", proof, true, "lib/f.ts"},
		{"missingFact", nil, true, ""},
		{"missingAncestry", proof, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := rebuildTSAliasFact{Kind: rebuildTSAliasConfig, Path: "tsconfig.json", Present: true, Digest: blake3.Sum256([]byte(raw)), Config: native, CallAliases: tc.proof}
			row, err := rebuildTSAliasConfigSidecarRow(f)
			require.NoError(t, err)
			rows := []rebuildSidecarRow{row, {Kind: rebuildTSAliasConfigFact, Path: []byte("jsconfig.json")}}
			if tc.ancestry {
				rows = append(rows, rebuildSidecarRow{Kind: rebuildTSAliasConfigFact, Path: []byte("app/tsconfig.json")}, rebuildSidecarRow{Kind: rebuildTSAliasConfigFact, Path: []byte("app/jsconfig.json")})
			}
			lease, digest := writeRebuildConfigFixture(t, rows...)
			_, aliases, err := openRebuildResolverConfigFacts(t.Context(), lease, digest)
			require.NoError(t, err)
			require.Equal(t, f, aliases["tsconfig.json"])
			probe := func(key string) (bool, error) { return key == "tsconfig.json", nil }
			point, err := aliases.callAliasSubstitution("app/use.ts", "@lib/exact", probe)
			require.NoError(t, err)
			require.Equal(t, tc.want, point)
			if tc.name != "missingFact" {
				return
			}
			// Identical old config rows, but signed with the v2 header.
			name := filepath.Join(lease, rebuildInputSidecarName)
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			old := bytes.Replace(data, []byte("gortex/build-inputs/v3\n"), []byte("gortex/build-inputs/v2\n"), 1)
			require.NotEqual(t, data, old)
			require.NoError(t, os.WriteFile(name, old, 0o600))
			_, aliases, err = openRebuildResolverConfigFacts(t.Context(), lease, blake3.Sum256(old))
			require.ErrorContains(t, err, "sidecar format")
			require.Nil(t, aliases)
			point, err = aliases.callAliasSubstitution("app/use.ts", "@lib/exact", probe)
			require.NoError(t, err)
			require.Empty(t, point)
		})
	}
}

func TestRebuildJSTSCallAliasFile(t *testing.T) {
	for _, tc := range []struct {
		name, point, present, rival, want string
		probeErr                          error
	}{
		{"exact", "lib/f.ts", "lib/f.ts", "", "lib/f.ts", nil},
		{"fileVsIndex", "lib/f.ts", "lib/f.ts", "lib/f/index.ts", "", nil},
		{"declarationRival", "lib/f.ts", "lib/f.ts", "lib/f.d.ts", "", nil},
		{"heldRival", "lib/f.ts", "lib/f.ts", "lib/f.jsx", "", nil},
		{"missingRivalProof", "lib/f.ts", "lib/f.ts", "lib/f.tsx", "", rebuildNamespaceNoAnswer{}},
		{"deniedRival", "lib/f.ts", "lib/f.ts", "lib/f.tsx", "", fmt.Errorf("probe: %w", errRebuildResolverInputDenied)},
		{"typedError", "lib/f.ts", "lib/f.ts", "lib/f.tsx", "", errors.New("bad namespace")},
		{"outside", "../f.ts", "../f.ts", "", "", nil},
		{"unsupportedExtension", "lib/f.vue", "lib/f.vue", "", "", nil},
		{"declarationPoint", "lib/f.d.ts", "lib/f.d.ts", "", "", nil},
		{"soleDirectoryIndex", "lib/f", "lib/f/index.ts", "", "", nil},
		{"explicitTSMissingButTSXPresent", "lib/f.ts", "lib/f.tsx", "", "", nil},
		{"directoryManifest", "lib/f.ts", "lib/f.ts", "lib/f/package.json", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := rebuildCallAliasFile(tc.point, func(key string) (bool, error) {
				if key == tc.present {
					return true, nil
				}
				if key == tc.rival {
					return tc.probeErr == nil, tc.probeErr
				}
				return false, nil
			})
			if tc.name == "typedError" {
				require.ErrorIs(t, err, tc.probeErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, file)
		})
	}
}

func TestRebuildJSTSCallAliasProofRowCap(t *testing.T) {
	const raw = `{"compilerOptions":{"paths":{"@lib/exact":["./lib/f.ts"]}}}`
	for _, tc := range []struct {
		name  string
		bytes int
	}{
		{"below", rebuildCppEntryLimit - 1},
		{"at", rebuildCppEntryLimit},
		{"above", rebuildCppEntryLimit + 1},
		{"5300Targets", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(raw)
			if tc.bytes == 0 {
				paths := make(map[string][]string, 5300)
				for i := range 5300 {
					paths[fmt.Sprintf("@generated/%04d", i)] = []string{fmt.Sprintf("./lib/f%04d.ts", i)}
				}
				var err error
				data, err = json.Marshal(map[string]any{"compilerOptions": map[string]any{"paths": paths}})
				require.NoError(t, err)
			}
			native, err := tsalias.ParseFrozenAliasConfig(data)
			require.NoError(t, err)
			proof := tsalias.ParseFrozenCallAliases(data)
			require.NotNil(t, proof)
			f := rebuildTSAliasFact{Kind: rebuildTSAliasConfig, Path: "tsconfig.json", Present: true, Digest: blake3.Sum256(data), Config: native, CallAliases: proof}
			full, err := rebuildTSAliasConfigSidecarRow(f)
			require.NoError(t, err)
			if tc.bytes != 0 {
				proof.BaseURL = "x"
				b, err := json.Marshal(full)
				require.NoError(t, err)
				proof.BaseURL += strings.Repeat("x", tc.bytes-len(b)-1)
				b, err = json.Marshal(full)
				require.NoError(t, err)
				require.Len(t, b, tc.bytes-1)
			} else {
				b, err := json.Marshal(full)
				require.NoError(t, err)
				require.Greater(t, len(b)+1, rebuildCppEntryLimit)
			}
			var buf bytes.Buffer
			w := bufio.NewWriter(&buf)
			left := rebuildInputEncodedLimit
			require.NoError(t, writeRebuildSidecarRow(t.Context(), w, &left, full), "Native row must stay admitted")
			require.NoError(t, w.Flush())
			if tc.bytes == 0 || tc.bytes > rebuildCppEntryLimit {
				f.CallAliases = nil
			}
			want, err := rebuildTSAliasConfigSidecarRow(f)
			require.NoError(t, err)
			b, err := json.Marshal(want)
			require.NoError(t, err)
			require.Equal(t, append(b, '\n'), buf.Bytes())
			require.Equal(t, len(b)+1, rebuildInputEncodedLimit-left)
		})
	}
}

func TestRebuildJSTSCallAliasAncestry(t *testing.T) {
	const raw = `{"compilerOptions":{"paths":{"@lib/exact":["./lib/f.ts"]}}}`
	native, err := tsalias.ParseFrozenAliasConfig([]byte(raw))
	require.NoError(t, err)
	root := rebuildTSAliasFact{Present: true, Config: native, CallAliases: tsalias.ParseFrozenCallAliases([]byte(raw))}
	for _, tc := range []struct {
		name, dir, want string
		mutate          func(rebuildTSAliasConfigs)
	}{
		{"clear", "app", "lib/f.ts", func(rebuildTSAliasConfigs) {}},
		{"skipped", "node_modules", "", func(rebuildTSAliasConfigs) {}},
		{"negativeRoot", "app", "", func(rows rebuildTSAliasConfigs) {
			r := root
			r.Present = false
			rows["tsconfig.json"] = r
		}},
		{"noNativeScope", "app", "", func(rows rebuildTSAliasConfigs) {
			r := root
			r.Config = nil
			rows["tsconfig.json"] = r
		}},
		{"rootJSConfig", "app", "", func(rows rebuildTSAliasConfigs) { rows["jsconfig.json"] = rebuildTSAliasFact{Present: true} }},
		{"nearJSConfig", "app", "", func(rows rebuildTSAliasConfigs) { rows["app/jsconfig.json"] = rebuildTSAliasFact{Present: true} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := rebuildTSAliasConfigs{"tsconfig.json": root, "jsconfig.json": {}, tc.dir + "/tsconfig.json": {}, tc.dir + "/jsconfig.json": {}}
			tc.mutate(rows)
			point, err := rows.callAliasSubstitution(tc.dir+"/use.ts", "@lib/exact", func(key string) (bool, error) {
				return key == "tsconfig.json", nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.want, point)
		})
	}
}

func TestRebuildJSTSCallAliasConfigSpelling(t *testing.T) {
	const raw = `{"compilerOptions":{"paths":{"@lib/exact":["./lib/f.ts"]}}}`
	native, err := tsalias.ParseFrozenAliasConfig([]byte(raw))
	require.NoError(t, err)
	rows := rebuildTSAliasConfigs{
		"tsconfig.json": {Present: true, Config: native, CallAliases: tsalias.ParseFrozenCallAliases([]byte(raw))},
		"jsconfig.json": {}, "app/tsconfig.json": {}, "app/jsconfig.json": {},
		"app/sub/tsconfig.json": {}, "app/sub/jsconfig.json": {},
	}
	for _, tc := range []struct {
		name, root, rival, want string
		closeApp                bool
	}{
		{"clear", "tsconfig.json", "", "lib/f.ts", true},
		{"foldedTSConfig", "tsconfig.json", "app/TSCONFIG.json", "", true},
		{"foldedJSConfig", "tsconfig.json", "app/JsConfig.json", "", true},
		{"rootCollision", "tsconfig.json", "TSConfig.json", "", true},
		{"rootWrongSpelling", "TSConfig.json", "", "", true},
		{"rootMissing", "", "", "", true},
		{"unclosedAncestor", "tsconfig.json", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ns rebuildResolverNamespace
			require.NoError(t, ns.add(rebuildNamespaceRow{"app", rebuildNamespaceDirectory}))
			require.NoError(t, ns.add(rebuildNamespaceRow{"app/sub", rebuildNamespaceDirectory}))
			for _, file := range []string{tc.root, tc.rival} {
				if file != "" {
					require.NoError(t, ns.add(rebuildNamespaceRow{file, rebuildNamespaceRegular}))
				}
			}
			require.NoError(t, ns.add(rebuildNamespaceRow{"app/sub", rebuildNamespaceCloseExact}))
			if tc.closeApp {
				require.NoError(t, ns.add(rebuildNamespaceRow{"app", rebuildNamespaceCloseExact}))
			}
			require.NoError(t, ns.add(rebuildNamespaceRow{".", rebuildNamespaceCloseExact}))
			require.NoError(t, ns.freeze())
			point, err := rows.callAliasSubstitution("app/sub/use.ts", "@lib/exact", ns.callAliasProbe())
			require.NoError(t, err)
			require.Equal(t, tc.want, point)
		})
	}
}

func TestRebuildJSTSCallAliasNamespaceSpelling(t *testing.T) {
	for _, tc := range []struct {
		name, dir, candidate, extra, query string
		close, want                        bool
	}{
		{"exactUppercase", "Lib", "F.ts", "", "Lib/F.ts", true, true},
		{"foldedFile", "lib", "F.ts", "", "lib/f.ts", true, false},
		{"foldedAncestor", "Lib", "F.ts", "", "lib/F.ts", true, false},
		{"collidingSpelling", "lib", "F.ts", "f.ts", "lib/F.ts", true, false},
		{"nonASCII", "lib", "f.ts", "K.ts", "lib/f.ts", true, false},
		{"unclosedParent", "lib", "f.ts", "", "lib/f.ts", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ns rebuildResolverNamespace
			require.NoError(t, ns.add(rebuildNamespaceRow{tc.dir, rebuildNamespaceDirectory}))
			require.NoError(t, ns.add(rebuildNamespaceRow{tc.dir + "/" + tc.candidate, rebuildNamespaceRegular}))
			if tc.extra != "" {
				require.NoError(t, ns.add(rebuildNamespaceRow{tc.dir + "/" + tc.extra, rebuildNamespaceRegular}))
			}
			if tc.close {
				require.NoError(t, ns.add(rebuildNamespaceRow{tc.dir, rebuildNamespaceCloseExact}))
			}
			require.NoError(t, ns.add(rebuildNamespaceRow{".", rebuildNamespaceCloseExact}))
			require.NoError(t, ns.freeze())
			found, err := ns.callAliasProbe()(tc.query)
			require.Equal(t, tc.want, found)
			if tc.want {
				require.NoError(t, err)
			} else {
				require.ErrorAs(t, err, new(rebuildNamespaceNoAnswer))
			}
		})
	}
}

func TestRebuildJSTSCallAliasGraphPath(t *testing.T) {
	const file = "lib/f.ts"
	for _, tc := range []struct{ name, origin, language, want string }{
		{"typescript", file, "typescript", file},
		{"javascript", file, "javascript", file},
		{"noReceipt", "", "typescript", ""},
		{"overlappingReceipt", "lib/other.ts", "typescript", ""},
		{"otherExtractor", file, "vue", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			census := rebuildExtractorCensus{
				originByGraphPath: map[string]string{file: tc.origin},
				byPath:            map[string]string{file: tc.language},
			}
			require.Equal(t, tc.want, rebuildCallAliasGraphPath(&census, file))
		})
	}
}

func TestRebuildJSTSCallAliasProofUsesOnlySpareEncodedBytes(t *testing.T) {
	const raw = `{"compilerOptions":{"paths":{"x":["./lib/f.ts"]}}}`
	native, err := tsalias.ParseFrozenAliasConfig([]byte(raw))
	require.NoError(t, err)
	f := rebuildTSAliasFact{Kind: rebuildTSAliasConfig, Path: "tsconfig.json", Present: true, Digest: blake3.Sum256([]byte(raw)), Config: native}
	mandatory, err := rebuildTSAliasConfigSidecarRow(f)
	require.NoError(t, err)
	b, err := json.Marshal(mandatory)
	require.NoError(t, err)
	f.CallAliases = tsalias.ParseFrozenCallAliases([]byte(raw))
	full, err := rebuildTSAliasConfigSidecarRow(f)
	require.NoError(t, err)

	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	left := len(b)
	require.ErrorIs(t, writeRebuildSidecarRow(t.Context(), w, &left, full), errRebuildCppCaptureLimit)
	left++ // Only room for the mandatory row and its newline.
	require.NoError(t, writeRebuildSidecarRow(t.Context(), w, &left, full))
	require.NoError(t, w.Flush())
	require.Equal(t, append(b, '\n'), buf.Bytes())
	require.Zero(t, left)
	require.NotNil(t, full.Config.CallAliases, "write did not mutate the supplied payload")

	first := rebuildSidecarRow{Kind: rebuildTSAliasConfigFact, Path: []byte("jsconfig.json")}
	lease, digest := writeRebuildConfigFixture(t, full, first)
	var paths []string
	require.NoError(t, visitRebuildInputSidecar(t.Context(), lease, digest, func(row rebuildSidecarRow) error {
		paths = append(paths, string(row.Path))
		return nil
	}))
	require.Equal(t, []string{"jsconfig.json", "tsconfig.json"}, paths, "charge any later mandatory rows before the optional proof")
}
