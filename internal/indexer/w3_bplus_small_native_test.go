// TEST-only three-arm producer. Never invokes the D26 launch entrypoint.
package indexer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

const w3BPlusSmallLabel = "bplus-small-fixture"
const w3BPlusSmallManifest = "61cb1e1363b8e6b2fadfa9a938c43217cf4cd878b028e8f9c008d91f5ea20555"
const w3BPlusSmallManifestJSON = "{\"commit\":\"fixture:bplus-small/v1\",\"corpus\":\"bplus-small-fixture\",\"scope\":\"mixed\",\"files\":{\"go.mod\":\"23e3af2ec2cfb1c8fbdc43599d5bfd68b556a67823409fe4c13f9c32635d5110\",\"held.php\":\"4a6af8de9797f584ed02e174ff3fc30b212bdf5a0986fa4cea953e275ca33f6e\",\"held.py\":\"7d32be2df8a3bb6b83af552940c55892d5a0221637bf23e56875d68deb129ee6\",\"held.txt\":\"aeb8db579dbe1c47caf74cdfb51b4b6aef199b8388cf41ddbe972dae54e64728\",\"peer.go\":\"14e073036b39aab76e211520418a95220a88c8fe2d9c152131544c8bad0ff0fc\",\"sample.go\":\"0dc7c1ec80cdd3ca1360555816c926058693bd2dcad66a5d96164a42f91d2f53\"}}\n"

var w3BPlusSmallSources = map[string]string{
	"go.mod":    "module example.org/r53fixture\n",
	"held.php":  "<?php\nfunction fixture_target() {}\nfunction fixture_caller() { fixture_target(); }\n",
	"held.py":   "class HeldOnly:\n    pass\n",
	"held.txt":  "This is the held plain-text document for the mixed fixture. Its full body belongs in the dedicated content index. The graph retains only a display snippet when the section exceeds the snippet limit. A second sentence confirms that the complete body, including the last words, is still available in the durable content store after the shadow drain.\n",
	"peer.go":   "package small\nfunc RehearsalPeer() { RehearsalCallee() }\nfunc FixtureCloneB(x int) int {\n    a := x + 1\n    b := a * 2\n    c := b + 3\n    d := c * 4\n    e := d + 5\n    f := e * 6\n    g := f + 7\n    h := g * 8\n    return h + 9\n}\n",
	"sample.go": "package small\nimport \"os\"\nfunc RehearsalCaller() {\n\tRehearsalCallee()\n\t_ = os.Getenv(\"R53FIXTURETOKEN\")\n}\nfunc RehearsalCallee() {}\nfunc FixtureCloneA(x int) int {\n    a := x + 1\n    b := a * 2\n    c := b + 3\n    d := c * 4\n    e := d + 5\n    f := e * 6\n    g := f + 7\n    h := g * 8\n    return h + 9\n}\n",
}

func w3BPlusProjectionMode(corpus, scope, marker string, fixture bool) bool {
	if fixture {
		return (corpus == w3BPlusSmallLabel && scope == "mixed" && marker == "1") ||
			(corpus == "gortex-r53-minicorpus" && scope == "supported" && (marker == "r53-minicorpus" || marker == "r53-external-p1"))
	}
	return (corpus == "gortex" || corpus == "gh-stack" || corpus == "prime-agent") &&
		(scope == "mixed" || scope == "supported") && marker == ""
}

func w3BPlusManifestAllowed(digest string, fixture bool) bool {
	if fixture {
		return digest == w3BPlusSmallManifest
	}
	return digest == w3BPlusManifest
}

func w3BPlusSmallInput(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range w3BPlusSmallSources {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0600))
	}
	return root
}

func TestW3BPlusSmallIdentity(t *testing.T) {
	require.True(t, w3BPlusProjectionMode(w3BPlusSmallLabel, "mixed", "1", true))
	require.False(t, w3BPlusProjectionMode(w3BPlusSmallLabel, "mixed", "1", false))
	require.False(t, w3BPlusProjectionMode(w3BPlusSmallLabel, "mixed", "", false))
	require.False(t, w3BPlusProjectionMode(w3BPlusSmallLabel, "mixed", "", true))
	require.False(t, w3BPlusProjectionMode("gortex", "mixed", "1", false))
	require.False(t, w3BPlusProjectionMode("gortex", "mixed", "1", true))
	require.False(t, w3BPlusProjectionMode("gortex", "mixed", "", true))
	require.True(t, w3BPlusProjectionMode("gortex", "mixed", "", false))
	require.True(t, w3BPlusProjectionMode("gortex", "supported", "", false))
	require.True(t, w3BPlusProjectionMode("gortex-r53-minicorpus", "supported", "r53-minicorpus", true))
	require.False(t, w3BPlusProjectionMode("gortex-r53-minicorpus", "supported", "r53-minicorpus", false))
	require.False(t, w3BPlusProjectionMode("gortex-r53-minicorpus", "supported", "", true))
	require.False(t, w3BPlusProjectionMode("gortex-r53-minicorpus", "mixed", "r53-minicorpus", true))
	require.False(t, w3BPlusProjectionMode("gortex", "supported", "r53-minicorpus", false))
	require.True(t, w3BPlusManifestAllowed(w3BPlusManifest, false))
	require.True(t, w3BPlusManifestAllowed(w3BPlusSmallManifest, true))
	require.False(t, w3BPlusManifestAllowed(w3BPlusSmallManifest, false))
	require.False(t, w3BPlusManifestAllowed(w3BPlusManifest, true))
	require.Equal(t, w3BPlusSmallManifest, fmt.Sprintf("%x", sha256.Sum256([]byte(w3BPlusSmallManifestJSON))))
}

// Exercise the actual observer gate through IndexCtx, with no capture journal
// or changes to the indexed data for the positive and negative cases.
func TestW3BPlusSmallExternalCut(t *testing.T) {
	cases := []struct {
		corpus, scope, marker string
		want                  int
	}{
		{"gortex", "mixed", "", 1},
		{w3BPlusSmallLabel, "mixed", "1", 1},
		{w3BPlusSmallLabel, "mixed", "", 0},
		{"gh-stack", "mixed", "1", 0},
		{"other", "mixed", "1", 0},
		{w3BPlusSmallLabel, "supported", "1", 0},
		{"gortex", "supported", "", 0},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Setenv("W3_CORPUS", tc.corpus)
			t.Setenv("W3_SCOPE", tc.scope)
			t.Setenv("W3_BPLUS_SMALL_FIXTURE", tc.marker)
			g, err := store_sqlite.Open(filepath.Join(t.TempDir(), "native.sqlite"))
			require.NoError(t, err)
			defer func() { require.NoError(t, g.Close()) }()
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			cfg := config.Default().Index
			cfg.Workers = 2
			cfg.SkipUntrackedAssets = false
			idx := New(g, reg, cfg, zap.NewNop())
			defer idx.Close()
			root := w3BPlusSmallInput(t)
			idx.SetRootPath(root)
			got := 0
			w3NativeGraphCut = func(name string, _ graph.Store) {
				if name == "post-external-calls" {
					got++
				}
			}
			defer func() { w3NativeGraphCut = nil }()
			_, err = idx.IndexCtx(t.Context(), root)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestW3BPlusSmallNativeProducer(t *testing.T) {
	root := w3BPlusSmallInput(t)
	out := t.TempDir()
	manifest := filepath.Join(out, "manifest.json")
	require.NoError(t, os.WriteFile(manifest, []byte(w3BPlusSmallManifestJSON), 0600))
	limits := filepath.Join(t.TempDir(), "limits.json")
	require.NoError(t, os.WriteFile(limits, []byte(`{"Rows":100000,"Bytes":33554432,"RowBytes":4194304}`), 0600))
	exe, err := os.Executable()
	require.NoError(t, err)
	exeSHA := w3NativeDigest(t, exe)
	for _, arm := range []struct{ name, route string }{{"ORACLE-D72-SELECTED", "shadow"}, {"ORACLE", "auto"}, {"ORACLE-DIRECT", "direct"}} {
		t.Run(arm.name, func(t *testing.T) {
			dir := filepath.Join(out, arm.name)
			require.NoError(t, os.Mkdir(dir, 0700))
			t.Setenv("W3_ROOT", root)
			t.Setenv("W3_OUT", dir)
			t.Setenv("W3_MANIFEST", manifest)
			t.Setenv("W3_CORPUS", w3BPlusSmallLabel)
			t.Setenv("W3_SCOPE", "mixed")
			t.Setenv("W3_PROFILE", "full")
			t.Setenv("W3_BPLUS_FLOOR", "1")
			t.Setenv("W3_BPLUS_SMALL_FIXTURE", "1")
			t.Setenv("W3_NATIVE_PATH", arm.route)
			if arm.route == "shadow" {
				t.Setenv("W3_NATIVE_K3", "selected")
				t.Setenv("W3_R51_CL", "")
				t.Setenv("W3_R51_LINEAGE_LIMITS", "")
				t.Setenv("W3_BPLUS_WRITER_SITES", "")
			} else {
				t.Setenv("W3_NATIVE_K3", "")
				t.Setenv("W3_R51_CL", "1")
				t.Setenv("W3_R51_LINEAGE_LIMITS", limits)
				t.Setenv("W3_BPLUS_WRITER_SITES", filepath.Join(out, "ORACLE-D72-SELECTED", w3BPlusSitesFile))
			}
			w3NativeLanguageProjection(t, true)
			if arm.name == "ORACLE" {
				w3BPlusSmallContent(t, dir)
			}
			require.NoError(t, os.WriteFile(filepath.Join(out, arm.name+".binary.sha256"), []byte(exeSHA+"  "+exe+"\n"), 0600))
		})
	}
	if !t.Failed() {
		w3BPlusSmallArchive(t, out)
	}
}

// Bind the actual FTS row to the declared fixture input, including the full
// body beyond the graph snippet limit and the exact current owner identity.
func w3BPlusSmallContent(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "native-content-fts.ndjson"))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	decoder := json.NewDecoder(f)
	var row [3]json.RawMessage
	require.NoError(t, decoder.Decode(&row))
	require.JSONEq(t, `"N"`, string(row[0]))
	require.JSONEq(t, `"held.txt::doc:section-1"`, string(row[1]))
	var doc struct {
		Body       string `json:"body"`
		FilePath   string `json:"file_path"`
		RepoPrefix string `json:"repo_prefix"`
		RowID      int64  `json:"fts_rowid"`
		ViewGen    int64  `json:"view_gen"`
		Ordinal    int64  `json:"ordinal"`
	}
	require.NoError(t, json.Unmarshal(row[2], &doc))
	require.Equal(t, strings.TrimSpace(w3BPlusSmallSources["held.txt"]), doc.Body)
	require.Equal(t, "held.txt", doc.FilePath)
	require.Empty(t, doc.RepoPrefix)
	require.Positive(t, doc.RowID)
	require.GreaterOrEqual(t, doc.ViewGen, int64(0))
	require.Equal(t, int64(1), doc.Ordinal)
	require.ErrorIs(t, decoder.Decode(&row), io.EOF)
}

// One bounded test-only archive. No chunk is emitted before the complete
// encoded total is checked. Logs carry actual observer receipts, not rows
// reconstructed from the tests' expectations.
func w3BPlusSmallArchive(t *testing.T, dir string) {
	t.Helper()
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	a := tar.NewWriter(z)
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture archive is not regular: %s", path)
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if err := a.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: 0600, Size: info.Size()}); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(a, f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		return closeErr
	}))
	require.NoError(t, a.Close())
	require.NoError(t, z.Close())
	const chunk = 3072
	whole := data.Bytes()
	count := (len(whole) + chunk - 1) / chunk
	encoded := base64.StdEncoding.EncodedLen(len(whole))
	require.Positive(t, count)
	require.LessOrEqual(t, encoded, 1<<20, "native fixture encoded archive exceeds 1 MiB")
	fmt.Printf("W3_BPLUS_FIXTURE_BEGIN native %d %d %x\n", count, encoded, sha256.Sum256(whole))
	for i := 0; i < count; i++ {
		part := whole[i*chunk : min((i+1)*chunk, len(whole))]
		fmt.Printf("W3_BPLUS_FIXTURE_CHUNK native %d %x %s\n", i, sha256.Sum256(part), base64.StdEncoding.EncodeToString(part))
	}
	fmt.Printf("W3_BPLUS_FIXTURE_END native %x\n", sha256.Sum256(whole))
}
