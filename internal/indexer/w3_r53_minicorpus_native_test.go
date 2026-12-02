package indexer

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

// Reuse the completed native observer, not the selected-only K3 arm, and
// archive only selected logical rows and their actual route/input receipts.
func TestW3R53NestContextNative(t *testing.T) {
	archive := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	exeSHA := w3NativeDigest(t, exe)
	for _, fixture := range w3R53MiniFixtureNames(t) {
		t.Run(fixture, func(t *testing.T) {
			dir := filepath.Join(archive, fixture)
			require.NoError(t, os.Mkdir(dir, 0700))
			root, manifest := w3R53MiniFixture(t, fixture)
			input, err := os.ReadFile(manifest)
			require.NoError(t, err)
			manifestSHA := w3NativeDigest(t, manifest)
			var spec w3NativeManifest
			require.NoError(t, json.Unmarshal(input, &spec))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), input, 0600))
			for _, arm := range []struct{ name, route string }{{"ORACLE-AUTO", "auto"}, {"ORACLE-SHADOW", "shadow"}, {"ORACLE-DIRECT", "direct"}} {
				t.Run(arm.name, func(t *testing.T) {
					out := t.TempDir()
					t.Setenv("W3_ROOT", root)
					t.Setenv("W3_OUT", out)
					t.Setenv("W3_MANIFEST", manifest)
					t.Setenv("W3_CORPUS", w3R53MiniCorpus)
					t.Setenv("W3_SCOPE", "supported")
					t.Setenv("W3_PROFILE", "full")
					t.Setenv("W3_BPLUS_SMALL_FIXTURE", "r53-minicorpus")
					t.Setenv("W3_NATIVE_PATH", arm.route)
					for _, key := range []string{"W3_BPLUS_FLOOR", "W3_NATIVE_K3", "W3_R51_CL", "W3_R51_LINEAGE_LIMITS", "W3_BPLUS_WRITER_SITES", "W3_PROFILE_FORMAT_CONTROL", "W3_PROFILE_QUERIES"} {
						t.Setenv(key, "")
					}
					trace, err := graph.R53StartNativeGuardTrace()
					require.NoError(t, err)
					defer trace.Close()
					candidate, err := graph.R53StartNativeCandidateTrace()
					require.NoError(t, err)
					defer candidate.Close()
					w3NativeLanguageProjection(t, true)
					guardTrace, err := trace.Finish()
					require.NoError(t, err)
					candidateTrace, err := candidate.Finish()
					require.NoError(t, err)
					accepted, err := os.ReadFile(filepath.Join(out, "accepted-inputs.ndjson"))
					require.NoError(t, err)
					w3R53MiniCheckAccepted(t, accepted, spec.Files)
					receipt, err := os.ReadFile(filepath.Join(out, "native-receipt.json"))
					require.NoError(t, err)
					var actual struct {
						ManifestSHA   string `json:"manifest_sha256"`
						RequestedPath string `json:"requested_path"`
						Shadow        *bool  `json:"shadow"`
						DrainedEdges  *int   `json:"drained_edges"`
					}
					require.NoError(t, json.Unmarshal(receipt, &actual))
					require.Equal(t, manifestSHA, actual.ManifestSHA)
					require.Equal(t, arm.route, actual.RequestedPath)
					require.NotNil(t, actual.Shadow)
					require.NotNil(t, actual.DrainedEdges)
					if arm.route != "auto" {
						require.Equal(t, arm.route == "shadow", *actual.Shadow)
					}
					if *actual.Shadow {
						require.Positive(t, *actual.DrainedEdges)
					} else {
						require.Zero(t, *actual.DrainedEdges)
					}
					rows := w3R53MiniProject(t, fixture, map[string]string{
						"raw-admission": filepath.Join(out, "native-raw-live.ndjson"),
						"after-main":    filepath.Join(out, "after-main.ndjson"),
						"publication":   filepath.Join(out, "publication.ndjson"),
					})
					require.NotEmpty(t, rows)
					b, err := json.Marshal(rows)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".json"), append(b, '\n'), 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".native-receipt.json"), receipt, 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".accepted-inputs.ndjson"), accepted, 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".binary.sha256"), []byte(exeSHA+"  "+exe+"\n"), 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".guard-trace.json"), guardTrace, 0600))
					require.NoError(t, os.WriteFile(filepath.Join(dir, arm.name+".candidate-trace.json"), candidateTrace, 0600))
				})
			}
		})
	}
	if !t.Failed() {
		w3BPlusSmallArchive(t, archive)
	}
}

// Every selected TypeScript source must enter the real parser input observer. A module manifest
// and the two JSON files can be support inputs rather than parser sources.
func w3R53MiniCheckAccepted(t *testing.T, accepted []byte, files map[string]string) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(accepted))
	seen := make(map[string]string)
	for {
		var row []string
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		require.Len(t, row, 3)
		require.Equal(t, "file", row[0])
		require.Contains(t, files, row[1])
		require.Equal(t, files[row[1]], row[2])
		require.NotContains(t, seen, row[1])
		seen[row[1]] = row[2]
	}
	for path, digest := range files {
		if filepath.Ext(path) == ".ts" {
			require.Equal(t, digest, seen[path], "missing accepted source or digest mismatch: %s", path)
		}
	}
}
