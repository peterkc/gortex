package indexer

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTypeScriptImplementsCaptureGuards(t *testing.T) {
	t.Run("args", func(t *testing.T) {
		const rootKey = "GORTEX_TS_CAPTURE_ROOT"
		const outKey = "GORTEX_TS_CAPTURE_OUT"
		const modeKey = "GORTEX_TS_CAPTURE_FIXTURE"
		for _, key := range []string{rootKey, outKey, modeKey} {
			t.Setenv(key, "") // Restore any inherited value after the subtests.
			require.NoError(t, os.Unsetenv(key))
		}
		root, out := t.TempDir(), t.TempDir()
		for _, tc := range []struct {
			name    string
			env     map[string]string
			want    *tsCaptureArgs
			wantErr string
		}{
			{name: "all_unset"},
			{name: "only_root_empty", env: map[string]string{rootKey: ""}, wantErr: rootKey},
			{name: "only_output_empty", env: map[string]string{outKey: ""}, wantErr: rootKey},
			{name: "only_fixture_empty", env: map[string]string{modeKey: ""}, wantErr: rootKey},
			{name: "relative_source", env: map[string]string{rootKey: "relative", outKey: out}, wantErr: rootKey},
			{name: "relative_output", env: map[string]string{rootKey: root, outKey: "relative"}, wantErr: outKey},
			{name: "empty_output_arg", env: map[string]string{rootKey: root, outKey: ""}, wantErr: outKey},
			{name: "empty_fixture_arg", env: map[string]string{rootKey: root, outKey: out, modeKey: ""}, wantErr: modeKey},
			{name: "pilot_args", env: map[string]string{rootKey: root, outKey: out}, want: &tsCaptureArgs{root: root, output: out}},
			{name: "fixture_args", env: map[string]string{rootKey: root, outKey: out, modeKey: "1"}, want: &tsCaptureArgs{root: root, output: out, fixture: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for key, value := range tc.env {
					t.Setenv(key, value)
				}
				got, err := tsCaptureLookupArgs()
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.want, got)
			})
		}
	})
	t.Run("pilot_manifest_digest", func(t *testing.T) {
		require.NoError(t, tsCaptureCheckPilotManifest(tsCapturePilotManifest))
		changed := append(slices.Clone(tsCapturePilotManifest), '\n')
		require.ErrorContains(t, tsCaptureCheckPilotManifest(changed), "pilot manifest digest mismatch")
	})
	t.Run("output_must_be_empty", func(t *testing.T) {
		out := t.TempDir()
		require.NoError(t, tsCaptureCheckOutput(out))
		file := filepath.Join(out, "existing")
		require.NoError(t, os.WriteFile(file, []byte("keep"), 0o600))
		require.ErrorContains(t, tsCaptureCheckOutput(out), "capture output must be empty")
		body, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, "keep", string(body))
	})
	t.Run("source_manifest", func(t *testing.T) {
		const content = "export interface Example {}\n"
		manifest := tsCaptureManifest{Count: 1, Files: map[string]string{
			"expected.ts": "2a80835d7ddd4c1405d85cefd7e6443c0eb50eb15bbfaa091c94882722c02497",
		}}
		for _, tc := range []struct {
			name, path, body, wantErr string
		}{
			{name: "matching_source", path: "expected.ts", body: content},
			{name: "unexpected_path", path: "unexpected.ts", body: content, wantErr: `unexpected source path "unexpected.ts"`},
			{name: "source_digest_mismatch", path: "expected.ts", body: content + "\n", wantErr: "source digest mismatch: expected.ts"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root, dest := t.TempDir(), t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(root, tc.path), []byte(tc.body), 0o600))
				files, err := tsCaptureCopyCorpus(root, dest, manifest)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					entries, err := os.ReadDir(dest)
					require.NoError(t, err)
					require.Empty(t, entries)
					return
				}
				require.NoError(t, err)
				require.Equal(t, map[string][]byte{"expected.ts": []byte(content)}, files)
				copied, err := os.ReadFile(filepath.Join(dest, "expected.ts"))
				require.NoError(t, err)
				require.Equal(t, content, string(copied))
			})
		}
		t.Run("incomplete_manifest", func(t *testing.T) {
			root, dest := t.TempDir(), t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "expected.ts"), []byte(content), 0o600))
			incomplete := tsCaptureManifest{Count: 2, Files: map[string]string{
				"expected.ts": manifest.Files["expected.ts"],
				"missing.ts":  manifest.Files["expected.ts"],
			}}
			files, err := tsCaptureCopyCorpus(root, dest, incomplete)
			require.ErrorContains(t, err, "source manifest incomplete")
			require.Nil(t, files)
		})
		t.Run("symlink_source", func(t *testing.T) {
			root, dest := t.TempDir(), t.TempDir()
			target := filepath.Join(t.TempDir(), "target.ts")
			require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
			if err := os.Symlink(target, filepath.Join(root, "expected.ts")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			files, err := tsCaptureCopyCorpus(root, dest, manifest)
			require.ErrorContains(t, err, `unexpected source path "expected.ts"`)
			require.Nil(t, files)
			entries, err := os.ReadDir(dest)
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	})
}

//go:embed testdata/typescript-implements/mixed-fixture-manifest.json
var tsCaptureMixedFixtureManifest []byte

func TestTypeScriptImplementsCaptureMixedFixture(t *testing.T) {
	root, err := filepath.Abs("testdata/typescript-implements/mixed-fixture")
	require.NoError(t, err)
	out := t.TempDir()
	run := &tsCaptureRun{start: time.Now(), step: captureSetup, fatal: t.Fatal}
	tsCapture(t, run, &tsCaptureArgs{root: root, output: out, fixture: true}, tsCaptureMixedFixtureManifest)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "capture.json", entries[0].Name())
	raw, err := os.ReadFile(filepath.Join(out, "capture.json"))
	require.NoError(t, err)
	var receipt struct{ Cuts []tsCaptureCut }
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.Len(t, receipt.Cuts, 3)
	wantFiles := map[string]string{
		"mixed/000.md": "markdown", "mixed/common.cjs": "javascript", "mixed/example.py": "python",
		"mixed/module.mjs": "javascript", "mixed/page.html": "html", "mixed/pixel.png": "image",
		"mixed/pre-commit": "bash", "mixed/program.c": "c", "mixed/script.js": "javascript",
		"mixed/settings.toml": "toml", "mixed/settings.yml": "yaml", "mixed/shape.svg": "image",
		"mixed/style.css": "css", "mixed/tool.sh": "bash", "owner.ts": "typescript",
		"package.json": "json", "tsconfig.json": "json",
	}
	for i, name := range []string{"native", "rebuild-selected", "rebuild-reopened"} {
		cut := receipt.Cuts[i]
		require.Equal(t, name, cut.Name)
		if i > 0 {
			wantFiles["mixed/plain.txt"] = "text"
		}
		got := make(map[string]string)
		for _, file := range cut.Files {
			got[file.Path] = file.Language
		}
		require.Equal(t, wantFiles, got, name)
	}
}

func TestTypeScriptImplementsCaptureReporting(t *testing.T) {
	// This list is the refusal protocol allowlist. The harness must use a
	// literal code so error or source text cannot become a code.
	rebuild := []tsCaptureStep{captureSelected, captureReopened}
	codes := map[tsCaptureCode][]tsCaptureStep{
		"invalid_arguments": {captureSetup}, "pilot_manifest_digest": {captureSetup},
		"manifest_decode": {captureSetup}, "manifest_count": {captureSetup},
		"output_directory": {captureSetup}, "scratch_directory": {captureSetup, captureSelected},
		"source_open": {captureSetup}, "corpus_copy": {captureSetup}, "declaration_parse": {captureSetup},
		"environment_set": {captureSetup}, "environment_restore": {captureCleanup},
		"source_close": {captureCleanup}, "scratch_cleanup": {captureCleanup},
		"native_store_open": {captureNative}, "native_store_close": {captureNative},
		"providers_enabled":        {captureNative, captureSelected},
		"native_boundary_repeated": {captureNative}, "native_index": {captureNative},
		"native_boundary_missing": {captureNative}, "native_inventory": {captureNative},
		"native_path": {captureNative}, "native_language": {captureNative}, "native_empty": {captureNative},
		"binary_path": {captureSelected, captureOutput}, "rebuild_head_open": rebuild,
		"rebuild_head_close": rebuild, "rebuild_snapshot_close": rebuild,
		"rebuild_worker": {captureSelected}, "rebuild_stages": {captureSelected},
		"rebuild_publication": rebuild, "rebuild_witness": rebuild, "rebuild_search_missing": rebuild,
		"rebuild_relation_coverage": rebuild, "rebuild_inventory": rebuild, "rebuild_typescript_missing": rebuild,
		"rebuild_file_coverage": rebuild, "rebuild_snapshot_read": rebuild,
		"edge_encoding":          {captureNative, captureSelected, captureReopened, captureOffers},
		"parse_offers_inventory": {captureOffers}, "parse_offer_type": {captureOffers},
		"parse_offer_key": {captureOffers}, "parse_offer_read": {captureOffers}, "parse_offer_decode": {captureOffers},
		"binary_open": {captureOutput}, "binary_read": {captureOutput},
		"reopened_cut_mismatch": {captureOutput}, "capture_output_open": {captureOutput},
		"capture_output_write": {captureOutput},
	}
	const codePattern = `[a-z][a-z0-9_]{0,47}`
	const secondsPattern = `[0-9]{1,5}(\.[0-9]{1,6})?`
	refusal := regexp.MustCompile(`^AC106-REFUSE ` + codePattern + ` step=` + codePattern + ` elapsed=` + secondsPattern + `$`)
	for code, steps := range codes {
		for _, step := range steps {
			t.Run(string(code)+"/"+string(step), func(t *testing.T) {
				var lines []string
				run := tsCaptureRun{
					start: time.Now().Add(-100000 * time.Second), step: step,
					fatal: func(args ...any) {
						require.Len(t, args, 1)
						lines = append(lines, fmt.Sprint(args[0]))
					},
				}
				run.check(true, code)
				require.Empty(t, lines)
				run.check(false, code)
				run.check(false, "scratch_cleanup")
				require.Equal(t, []string{fmt.Sprintf("AC106-REFUSE %s step=%s elapsed=99999.999999", code, step)}, lines)
				require.Regexp(t, refusal, lines[0])
			})
		}
	}
	t.Run("plain_decimal", func(t *testing.T) {
		sec := regexp.MustCompile(`^` + secondsPattern + `$`)
		for _, tc := range []struct {
			duration time.Duration
			want     string
		}{
			{-time.Second, "0.000000"}, {time.Nanosecond, "0.000000"},
			{time.Microsecond, "0.000001"}, {2500 * time.Millisecond, "2.500000"},
			{100000*time.Second - time.Nanosecond, "99999.999999"}, {100000 * time.Second, "99999.999999"},
		} {
			seconds := tsCaptureSeconds(tc.duration)
			for _, step := range []tsCaptureStep{captureNative, captureSelected, captureReopened} {
				line := tsCapturePartLine(step, seconds)
				prefix := fmt.Sprintf("AC106-PART %s seconds=", step)
				require.Equal(t, prefix+tc.want, line)
				require.Regexp(t, sec, line[len(prefix):])
			}
			want := "capture timing: native_index_and_drain_seconds=" + tc.want +
				" rebuild_selected_seconds=" + tc.want + " rebuild_reopen_read_seconds=" + tc.want
			require.Equal(t, want, (tsCaptureTiming{seconds, seconds, seconds}).line())
		}
	})
	t.Run("failure_sites_use_the_protocol", func(t *testing.T) {
		fset := token.NewFileSet()
		src, err := goparser.ParseFile(fset, "typescript_implements_capture_test.go", nil, 0)
		require.NoError(t, err)
		seen := make(map[tsCaptureCode]bool)
		ast.Inspect(src, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			pos := fset.Position(call.Pos())
			if ident, ok := call.Fun.(*ast.Ident); ok {
				require.NotEqual(t, "panic", ident.Name, "%s: report a refusal instead", pos)
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			owner, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch owner.Name {
			case "require", "assert":
				t.Fatalf("%s: report a refusal instead of calling %s", pos, owner.Name)
			case "t":
				switch sel.Sel.Name {
				case "Error", "Errorf", "Fatal", "Fatalf", "Fail", "FailNow":
					t.Fatalf("%s: route test failures through the refusal reporter", pos)
				}
			case "r", "run":
				if sel.Sel.Name == "check" {
					require.Len(t, call.Args, 2, "%s", pos)
					lit, ok := call.Args[1].(*ast.BasicLit)
					require.True(t, ok, "%s: refusal code must be a literal", pos)
					code, err := strconv.Unquote(lit.Value)
					require.NoError(t, err, "%s", pos)
					require.Contains(t, codes, tsCaptureCode(code), "%s: refusal code has no line test", pos)
					seen[tsCaptureCode(code)] = true
				}
			}
			return true
		})
		require.Len(t, seen, len(codes), "remove any retired refusal codes from the allowlist")
	})
}
