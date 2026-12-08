package indexer

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
			require.Equal(t, tc.want, aliases.callAliasSubstitution("app/use.ts", "@lib/exact"))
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
			require.Empty(t, aliases.callAliasSubstitution("app/use.ts", "@lib/exact"))
		})
	}
}

func TestRebuildJSTSCallAliasFile(t *testing.T) {
	for _, tc := range []struct {
		name, point, rival, want string
		probeErr                 error
	}{
		{"exact", "lib/f.ts", "", "lib/f.ts", nil},
		{"fileVsIndex", "lib/f.ts", "lib/f/index.ts", "", nil},
		{"heldOrDeclarationRival", "lib/f.ts", "lib/f.d.ts", "", nil},
		{"missingRivalProof", "lib/f.ts", "lib/f.tsx", "", rebuildNamespaceNoAnswer{}},
		{"typedError", "lib/f.ts", "lib/f.tsx", "", errors.New("bad namespace")},
		{"outside", "../f.ts", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := rebuildCallAliasFile(tc.point, func(key string) (bool, error) {
				if key == "../f.ts" || key == "lib/f.ts" {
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
