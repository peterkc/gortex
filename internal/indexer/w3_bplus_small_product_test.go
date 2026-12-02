// TEST-only two-arm producer. No D26, VM or production evidence credit.
package indexer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const w3BPlusSmallLabel = "bplus-small-fixture"
const w3BPlusSmallManifest = "61cb1e1363b8e6b2fadfa9a938c43217cf4cd878b028e8f9c008d91f5ea20555"

var w3BPlusSmallSources = map[string]string{
	"go.mod":    "module example.org/r53fixture\n",
	"held.php":  "<?php\nfunction fixture_target() {}\nfunction fixture_caller() { fixture_target(); }\n",
	"held.py":   "class HeldOnly:\n    pass\n",
	"held.txt":  "This is the held plain-text document for the mixed fixture. Its full body belongs in the dedicated content index. The graph retains only a display snippet when the section exceeds the snippet limit. A second sentence confirms that the complete body, including the last words, is still available in the durable content store after the shadow drain.\n",
	"peer.go":   "package small\nfunc RehearsalPeer() { RehearsalCallee() }\nfunc FixtureCloneB(x int) int {\n    a := x + 1\n    b := a * 2\n    c := b + 3\n    d := c * 4\n    e := d + 5\n    f := e * 6\n    g := f + 7\n    h := g * 8\n    return h + 9\n}\n",
	"sample.go": "package small\nimport \"os\"\nfunc RehearsalCaller() {\n\tRehearsalCallee()\n\t_ = os.Getenv(\"R53FIXTURETOKEN\")\n}\nfunc RehearsalCallee() {}\nfunc FixtureCloneA(x int) int {\n    a := x + 1\n    b := a * 2\n    c := b + 3\n    d := c * 4\n    e := d + 5\n    f := e * 6\n    g := f + 7\n    h := g * 8\n    return h + 9\n}\n",
}

// The exact v4 CI transfer receipt binds the full native inventory. Do not
// accept a replacement transfer manifest (even one matching changed files).
const w3BPlusSmallNativeTransfer = "f364a0133bae78c79d0a7ea891295e659620c8c6fcc6eac98b7d971f147a6c68"

func w3ProductProjectionMode(corpus, scope, marker, observer string, fixture bool) bool {
	if fixture {
		return corpus == w3BPlusSmallLabel && scope == "mixed" && marker == "1" && observer == "1"
	}
	return (corpus == "gortex" || corpus == "gh-stack" || corpus == "prime-agent") &&
		(scope == "mixed" || scope == "supported") && marker == "" && observer == ""
}

func TestW3BPlusSmallProductIdentity(t *testing.T) {
	require.True(t, w3ProductProjectionMode(w3BPlusSmallLabel, "mixed", "1", "1", true))
	require.False(t, w3ProductProjectionMode(w3BPlusSmallLabel, "mixed", "", "1", true))
	require.False(t, w3ProductProjectionMode(w3BPlusSmallLabel, "mixed", "1", "", true))
	require.False(t, w3ProductProjectionMode(w3BPlusSmallLabel, "supported", "1", "1", true))
	require.False(t, w3ProductProjectionMode("gortex", "mixed", "1", "1", true))
	for _, corpus := range []string{"gortex", "gh-stack", "prime-agent"} {
		for _, scope := range []string{"mixed", "supported"} {
			require.True(t, w3ProductProjectionMode(corpus, scope, "", "", false))
		}
	}
	// Invoke the actual launch test in a separate process. A refusal must
	// occur before any owner or child receipt is emitted.
	exe, err := os.Executable()
	require.NoError(t, err)
	root, out, manifest := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "manifest.json")
	for _, tc := range []struct{ name, corpus, marker, observer string }{
		{"fixture-label", w3BPlusSmallLabel, "", ""},
		{"fixture-markers", w3BPlusSmallLabel, "1", "1"},
		{"fixture-mode", "gortex", "1", ""},
		{"observer-mode", "gortex", "", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("W3_ROOT", root)
			t.Setenv("W3_OUT", out)
			t.Setenv("W3_MANIFEST", manifest)
			t.Setenv("W3_CORPUS", tc.corpus)
			t.Setenv("W3_SCOPE", "mixed")
			t.Setenv("W3_BPLUS_SMALL_FIXTURE", tc.marker)
			t.Setenv("R53_SMALL_FIXTURE_CHILD", tc.observer)
			output, err := exec.CommandContext(t.Context(), exe, "-test.run=^TestW3ProductProjection$", "-test.timeout=2m").CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "%s", output)
			require.Equal(t, 1, exitErr.ExitCode(), "%s", output)
			require.Contains(t, string(output), "foreign product projection corpus/scope/mode")
			entries, err := os.ReadDir(out)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func w3BPlusSmallFileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func w3BPlusSmallCheckNative(root string) error {
	path := filepath.Join(root, "transfer.json")
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<10 {
		return fmt.Errorf("invalid fixture native transfer manifest type or size")
	}
	transfer, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(transfer)) != w3BPlusSmallNativeTransfer {
		return fmt.Errorf("fixture native transfer manifest SHA mismatch")
	}
	var receipt struct {
		Schema string            `json:"schema"`
		Phase  string            `json:"phase"`
		Files  map[string]string `json:"files"`
	}
	if err := json.Unmarshal(transfer, &receipt); err != nil {
		return err
	}
	if receipt.Schema != "w3-bplus-ci-fixture-transfer/1" || receipt.Phase != "native" || len(receipt.Files) != 86 || receipt.Files["manifest.json"] != w3BPlusSmallManifest {
		return fmt.Errorf("fixture native transfer identity/inventory mismatch")
	}
	seen := 0
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch rel {
			case ".", "ORACLE", "ORACLE-DIRECT", "ORACLE-D72-SELECTED":
				return nil
			default:
				return fmt.Errorf("extra fixture native directory %q", rel)
			}
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular fixture native file %q", rel)
		}
		if rel == "transfer.json" {
			return nil
		}
		want, ok := receipt.Files[rel]
		if !ok {
			return fmt.Errorf("extra fixture native file %q", rel)
		}
		got, err := w3BPlusSmallFileSHA(path)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("fixture native SHA mismatch for %q", rel)
		}
		seen++
		return nil
	}); err != nil {
		return err
	}
	if seen != len(receipt.Files) {
		return fmt.Errorf("missing fixture native files: seen %d of %d", seen, len(receipt.Files))
	}
	return nil
}

func TestW3BPlusSmallNativeReceiptPin(t *testing.T) {
	pinned := filepath.Join("testdata", "w3-bplus-small-native")
	require.NoError(t, w3BPlusSmallCheckNative(pinned))
	// Change only disposable copies, never the verified native testdata.
	for _, tc := range []struct{ name, want string; change func(*testing.T, string) }{
		{"missing", "missing fixture native files", func(t *testing.T, root string) {
			require.NoError(t, os.Remove(filepath.Join(root, "manifest.json")))
		}},
		{"changed", "fixture native SHA mismatch", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "manifest.json"), nil, 0600))
		}},
		{"extra", "extra fixture native file", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "extra"), nil, 0600))
		}},
		{"transfer", "fixture native transfer manifest SHA mismatch", func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "transfer.json"), nil, 0600))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(pinned)))
			tc.change(t, root)
			require.ErrorContains(t, w3BPlusSmallCheckNative(root), tc.want)
		})
	}
}

func TestW3BPlusSmallJoinedProducer(t *testing.T) {
	nativeRoot, err := filepath.Abs(filepath.Join("testdata", "w3-bplus-small-native"))
	require.NoError(t, err)
	require.NoError(t, w3BPlusSmallCheckNative(nativeRoot))
	nativeDir := filepath.Join(nativeRoot, "ORACLE-D72-SELECTED")

	root := t.TempDir()
	for name, body := range w3BPlusSmallSources {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0600))
	}
	manifestBytes, err := os.ReadFile(filepath.Join(nativeRoot, "manifest.json"))
	require.NoError(t, err)
	out := t.TempDir()
	manifest := filepath.Join(out, "manifest.json")
	require.NoError(t, os.WriteFile(manifest, manifestBytes, 0600))
	exe, err := os.Executable()
	require.NoError(t, err)
	exeSHA, err := w3BPlusSmallFileSHA(exe)
	require.NoError(t, err)
	for _, arm := range []struct {
		name  string
		spill int
	}{{"PRODUCT", 1 << 20}, {"PRODUCT-1", 1}} {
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
			t.Setenv("W3_R51_CL", "1")
			t.Setenv("W3_SPILL_BYTES", strconv.Itoa(arm.spill))
			t.Setenv("W3_BPLUS_SMALL_FIXTURE", "1")
			t.Setenv("R53_SMALL_FIXTURE_CHILD", "1")
			t.Setenv("W3_PRODUCT_CHILD", "")
			t.Setenv("W3_HISTORY_PARSE_DIR", "")
			t.Setenv("W3_ARRIVAL", "")
			t.Setenv("W3_PROFILE_QUERIES", "")
			require.True(t, w3ObserveExternalCut())
			w3ProductProjection(t, true)
			for _, name := range []string{"product-input.ndjson", "owner-inputs.ndjson", "frozen-inputs.ndjson.gz", "d72-coverage.ndjson", "post-external-calls.ndjson", "before-restore.ndjson", "post-restore.ndjson", "product-complete.ndjson"} {
				require.FileExists(t, filepath.Join(dir, name))
			}
			w3BPlusSmallProductCodec(t, dir, nativeDir, arm.spill)
			require.NoError(t, os.WriteFile(filepath.Join(out, arm.name+".binary.sha256"), []byte(exeSHA+"  "+exe+"\n"), 0600))
		})
	}
	if !t.Failed() {
		require.NoError(t, w3BPlusSmallCheckNative(nativeRoot))
		w3BPlusSmallProductArchive(t, out)
	}
}

func w3BPlusSmallProductArchive(t *testing.T, dir string) {
	t.Helper()
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	a := tar.NewWriter(z)
	var rawBytes int64 = 1024 // the two final tar blocks
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if d.IsDir() {
			if name == "." || name == "PRODUCT" || name == "PRODUCT-1" {
				return nil
			}
			return fmt.Errorf("unexpected fixture Product directory %q", name)
		}
		arm, file, inArm := strings.Cut(name, "/")
		if inArm {
			if (arm != "PRODUCT" && arm != "PRODUCT-1") || file == "" || strings.Contains(file, "/") || strings.Contains(file, "\\") {
				return fmt.Errorf("unexpected fixture Product path %q", name)
			}
		} else if name != "manifest.json" && name != "PRODUCT.binary.sha256" && name != "PRODUCT-1.binary.sha256" {
			return fmt.Errorf("unexpected fixture Product root file %q", name)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture Product archive is not regular: %q", name)
		}
		if info.Size() > 64<<20 {
			return fmt.Errorf("fixture Product member exceeds raw limit: %q", name)
		}
		rawBytes += 512 + ((info.Size()+511)/512)*512
		if rawBytes > 64<<20 {
			return fmt.Errorf("fixture Product archive exceeds 64 MiB raw limit")
		}
		if err := a.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: info.Size(), Format: tar.FormatUSTAR}); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(a, f)
		return errors.Join(err, f.Close())
	}))
	require.NoError(t, a.Close())
	require.NoError(t, z.Close())
	const chunk = 3072
	whole := data.Bytes()
	count := (len(whole) + chunk - 1) / chunk
	encoded := base64.StdEncoding.EncodedLen(len(whole))
	require.Positive(t, count)
	require.LessOrEqual(t, encoded, 1<<20, "Product fixture encoded archive exceeds 1 MiB")
	fmt.Printf("W3_BPLUS_FIXTURE_BEGIN product %d %d %x\n", count, encoded, sha256.Sum256(whole))
	for i := 0; i < count; i++ {
		part := whole[i*chunk : min((i+1)*chunk, len(whole))]
		fmt.Printf("W3_BPLUS_FIXTURE_CHUNK product %d %x %s\n", i, sha256.Sum256(part), base64.StdEncoding.EncodeToString(part))
	}
	fmt.Printf("W3_BPLUS_FIXTURE_END product %x\n", sha256.Sum256(whole))
}
