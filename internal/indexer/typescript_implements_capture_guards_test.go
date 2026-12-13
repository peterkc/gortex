package indexer

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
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
	t.Run("setup_refusals", func(t *testing.T) {
		for _, tc := range []struct {
			name, env, code      string
			gitFile, parseExists bool
		}{
			{name: "external_calls", env: "GORTEX_SYNTH_EXTERNAL_CALLS", code: "nondefault_environment"},
			{name: "reconcile", env: "GORTEX_RESOLVE_FROM_RECONCILE", code: "nondefault_environment"},
			{name: "index_workers", env: "GORTEX_INDEX_WORKERS", code: "nondefault_environment"},
			{name: "no_git", code: "corpus_git_directory"},
			{name: "git_file", code: "corpus_git_directory", gitFile: true},
			{name: "parse_exists", code: "parse_directory_create", parseExists: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				const stop = "capture refused"
				for _, key := range []string{"GORTEX_SYNTH_EXTERNAL_CALLS", "GORTEX_RESOLVE_FROM_RECONCILE", "GORTEX_INDEX_WORKERS", "GORTEX_TS_CAPTURE_WORKERS"} {
					t.Setenv(key, "")
				}
				root, out := t.TempDir(), t.TempDir()
				if tc.env != "" {
					t.Setenv(tc.env, "1")
				}
				if tc.env != "" || tc.parseExists {
					require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o700))
				} else if tc.gitFile {
					require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: elsewhere\n"), 0o600))
				}
				parseDir := filepath.Join(filepath.Dir(root), "capture-parse")
				if tc.parseExists {
					require.NoError(t, os.Mkdir(parseDir, 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(parseDir, "keep"), []byte("keep"), 0o600))
				}
				body := []byte("export interface Example {}\n")
				require.NoError(t, os.WriteFile(filepath.Join(root, "example.ts"), body, 0o600))
				manifest, err := json.Marshal(tsCaptureManifest{Count: 1, Files: map[string]string{"example.ts": tsCaptureSHA(body)}})
				require.NoError(t, err)
				var line string
				run := &tsCaptureRun{start: time.Now(), step: captureSetup, fatal: func(args ...any) {
					line = fmt.Sprint(args...)
					panic(stop)
				}}
				require.PanicsWithValue(t, stop, func() {
					tsCapture(t, run, &tsCaptureArgs{root: root, output: out, fixture: true}, manifest)
				})
				require.Regexp(t, `^AC106-REFUSE `+tc.code+` step=setup elapsed=[0-9]{1,5}\.[0-9]{6}$`, line)
				if tc.parseExists {
					keep, err := os.ReadFile(filepath.Join(parseDir, "keep"))
					require.NoError(t, err)
					require.Equal(t, "keep", string(keep))
				}
				entries, err := os.ReadDir(out)
				require.NoError(t, err)
				require.Empty(t, entries)
			})
		}
	})
	t.Run("effective_config", func(t *testing.T) {
		const workerEnv = "GORTEX_TS_CAPTURE_WORKERS"
		for _, key := range []string{workerEnv, "CI", "GITHUB_ACTIONS", "GORTEX_INDEX_WORKERS"} {
			t.Setenv(key, "")
			require.NoError(t, os.Unsetenv(key))
		}
		root, scratch := t.TempDir(), t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex.yaml"), []byte("index:\n  workers: 3\n  coverage:\n    clones:\n      enabled: false\nexclude: [local-scratch/]\n"), 0o600))
		manager, err := config.NewConfigManager(filepath.Join(scratch, "daemon-global.yaml"))
		require.NoError(t, err)
		require.NoError(t, manager.Global().AddRepo(config.RepoEntry{Path: root, Name: "fixture"}))
		manager.LoadWorkspaceConfig("fixture", root)
		want := manager.GetRepoConfig("fixture").Index
		require.Equal(t, 3, want.Workers)
		require.False(t, want.Coverage.IsEnabled("clones"))
		require.Contains(t, want.Exclude, "local-scratch/")

		got, err := tsCaptureIndexConfig(root, scratch)
		require.NoError(t, err)
		require.Equal(t, want, got, "without a worker override, capture must match the workspace config merge")

		// This is the only allowed IndexConfig difference, and only locally.
		allowedLocalDifferences := []string{"Workers"}
		t.Setenv(workerEnv, "2")
		got, err = tsCaptureIndexConfig(root, scratch)
		require.NoError(t, err)
		require.Equal(t, 2, got.Workers)
		before, after := reflect.ValueOf(want), reflect.ValueOf(got)
		var changed []string
		for i := range before.NumField() {
			if !reflect.DeepEqual(before.Field(i).Interface(), after.Field(i).Interface()) {
				changed = append(changed, before.Type().Field(i).Name)
			}
		}
		require.Equal(t, allowedLocalDifferences, changed)

		for _, key := range []string{"CI", "GITHUB_ACTIONS"} {
			t.Run(key, func(t *testing.T) {
				t.Setenv(key, "true")
				_, err := tsCaptureIndexConfig(root, scratch)
				require.Error(t, err)
			})
		}
		for _, invalid := range []string{"", "0", "not-a-count"} {
			t.Setenv(workerEnv, invalid)
			_, err := tsCaptureIndexConfig(root, scratch)
			require.Error(t, err)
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
		t.Run("root_git_is_not_source", func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "expected.ts"), []byte(content), 0o600))
			require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "private"), []byte("not source"), 0o600))
			files, err := tsCaptureCopyCorpus(root, "", manifest)
			require.NoError(t, err)
			require.Equal(t, map[string][]byte{"expected.ts": []byte(content)}, files)
			require.NoError(t, os.MkdirAll(filepath.Join(root, "nested", ".git"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "nested", ".git", "private"), []byte("not source"), 0o600))
			_, err = tsCaptureCopyCorpus(root, "", manifest)
			require.ErrorContains(t, err, `unexpected source path "nested/.git/private"`)
		})
		t.Run("copy_rejects_root_git_directory", func(t *testing.T) {
			root, dest := t.TempDir(), t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "private"), []byte("not source"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "expected.ts"), []byte(content), 0o600))
			_, err := tsCaptureCopyCorpus(root, dest, manifest)
			require.ErrorContains(t, err, `unexpected source path ".git/private"`)
		})
		t.Run("read_rejects_root_git_file", func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: elsewhere\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "expected.ts"), []byte(content), 0o600))
			_, err := tsCaptureCopyCorpus(root, "", manifest)
			require.ErrorContains(t, err, `unexpected source path ".git"`)
		})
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

const tsCaptureMixedFixtureRoot = "testdata/typescript-implements/mixed-fixture"

func tsCaptureInputClass(name string) string {
	base := path.Base(name)
	switch base {
	case "pre-commit", "pre-push":
		return "extensionless shell hook"
	}
	if strings.HasSuffix(base, ".d.mts") {
		return ".d.mts"
	}
	if ext := path.Ext(base); ext != "" {
		return ext
	}
	return base
}

func TestTypeScriptImplementsCaptureInputClasses(t *testing.T) {
	var pilot tsCaptureManifest
	require.NoError(t, json.Unmarshal(tsCapturePilotManifest, &pilot))
	require.Len(t, pilot.Files, pilot.Count)
	fixture := make(map[string]bool)
	require.NoError(t, fs.WalkDir(os.DirFS(tsCaptureMixedFixtureRoot), ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			fixture[tsCaptureInputClass(name)] = true
		}
		return err
	}))
	missing := make(map[string]bool)
	for name := range pilot.Files {
		class := tsCaptureInputClass(name)
		// Keep declaration modules out of the mixed fixture until the
		// rebuild's held-scope coverage for .mts files is settled.
		if class != ".d.mts" && !fixture[class] {
			missing[class] = true
		}
	}
	require.Empty(t, missing, "pilot input classes missing from the mixed fixture")
}

func tsCaptureInitFixtureCheckout(t *testing.T, fixture string, manifestBytes []byte) string {
	t.Helper()
	var manifest tsCaptureManifest
	require.NoError(t, json.Unmarshal(manifestBytes, &manifest))
	root := t.TempDir()
	_, err := tsCaptureCopyCorpus(fixture, root, manifest)
	require.NoError(t, err)
	tsCaptureFixtureGit(t, root, "init", "-q", "--template=")
	tsCaptureFixtureGit(t, root, "add", "-f", "--", ".")
	return root
}

func tsCaptureFixtureGit(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = root
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(item string) bool {
		return strings.HasPrefix(item, "GIT_")
	}), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Empty(t, output)
}

func TestTypeScriptImplementsCaptureMixedFixture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("rebuild build worker is not supported on Windows")
	}
	root, err := filepath.Abs(tsCaptureMixedFixtureRoot)
	require.NoError(t, err)
	out := t.TempDir()
	run := &tsCaptureRun{start: time.Now(), step: captureSetup, fatal: t.Fatal}
	checkout := tsCaptureInitFixtureCheckout(t, root, tsCaptureMixedFixtureManifest)
	var manifest tsCaptureManifest
	require.NoError(t, json.Unmarshal(tsCaptureMixedFixtureManifest, &manifest))
	// An otherwise indexable, tracked file must not bypass the stock matcher.
	const excluded = "vendor/not-indexed.js"
	body := []byte("export function skipped() { return 0; }\n")
	require.NoError(t, os.Mkdir(filepath.Join(checkout, "vendor"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, excluded), body, 0o600))
	tsCaptureFixtureGit(t, checkout, "add", "-f", "--", excluded)
	manifest.Files[excluded] = tsCaptureSHA(body)
	manifest.Count++
	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	tsCapture(t, run, &tsCaptureArgs{root: checkout, output: out, fixture: true}, manifestBytes)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "capture.json", entries[0].Name())
	raw, err := os.ReadFile(filepath.Join(out, "capture.json"))
	require.NoError(t, err)
	var receipt struct {
		Cuts      []tsCaptureCut
		FileGraph tsCaptureInputs  `json:"rebuild_file_graph_inputs"`
		Offers    []tsCaptureOffer `json:"rebuild_parse_offers"`
	}
	require.NoError(t, json.Unmarshal(raw, &receipt))
	require.Len(t, receipt.Cuts, 3)
	for _, cut := range receipt.Cuts[1:] {
		require.NotNil(t, cut.Witness)
		require.True(t, cut.Witness.UsesGitIgnorePolicy)
	}
	require.Equal(t, "rebuild-file-graph", receipt.FileGraph.Boundary)
	require.NotEmpty(t, receipt.Offers)
	for _, offer := range receipt.Offers {
		require.NotEqual(t, excluded, offer.File)
	}
	wantFiles := map[string]string{
		"mixed/.gitattributes": "gitattributes", "mixed/.gitignore": "gitignore",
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
		got := make(map[string]string)
		for _, file := range cut.Files {
			got[file.Path] = file.Language
		}
		// Native streams text without a file metadata row; do not pin that
		// census difference against the rebuild's manifest.
		delete(got, "mixed/plain.txt")
		require.Equal(t, wantFiles, got, name)
	}
}

func TestTypeScriptImplementsCaptureReporting(t *testing.T) {
	// This list is the refusal protocol allowlist. The harness must use a
	// literal code so error or source text cannot become a code.
	codes := map[tsCaptureCode]struct{}{
		"binary_open": {}, "binary_path": {}, "binary_read": {},
		"capture_output_open": {}, "capture_output_write": {}, "corpus_copy": {},
		"index_config": {}, "nondefault_environment": {}, "corpus_git_directory": {},
		"declaration_parse": {}, "edge_encoding": {}, "environment_restore": {},
		"environment_set": {}, "invalid_arguments": {}, "manifest_count": {},
		"manifest_decode": {}, "native_boundary_missing": {}, "native_boundary_repeated": {},
		"native_empty": {}, "native_index": {}, "native_inventory": {},
		"native_language": {}, "native_path": {}, "native_store_close": {},
		"native_store_open": {}, "output_directory": {}, "parse_directory_create": {}, "parse_offer_decode": {},
		"parse_offer_key": {}, "parse_offer_read": {}, "parse_offer_type": {},
		"parse_offers_inventory": {}, "pilot_manifest_digest": {}, "providers_enabled": {},
		"rebuild_file_coverage": {}, "rebuild_head_close": {}, "rebuild_head_open": {},
		"rebuild_inventory": {}, "rebuild_publication": {}, "rebuild_recipe": {}, "rebuild_relation_coverage": {},
		"rebuild_request_digest": {}, "rebuild_search_missing": {}, "rebuild_snapshot_close": {}, "rebuild_snapshot_read": {},
		"rebuild_stages": {}, "rebuild_typescript_missing": {}, "rebuild_witness": {},
		"rebuild_worker": {}, "reopened_cut_mismatch": {}, "scratch_cleanup": {},
		"scratch_directory": {}, "source_close": {}, "source_open": {},
	}
	const codePattern = `[a-z][a-z0-9_]{0,47}`
	const secondsPattern = `[0-9]{1,5}(\.[0-9]{1,6})?`
	refusal := regexp.MustCompile(`^AC106-REFUSE ` + codePattern + ` step=` + codePattern + ` elapsed=` + secondsPattern + `$`)
	for code := range codes {
		require.Regexp(t, "^"+codePattern+"$", string(code))
	}
	for _, step := range []tsCaptureStep{captureSetup, captureNative, captureSelected, captureReopened, captureOffers, captureOutput, captureCleanup} {
		t.Run(string(step), func(t *testing.T) {
			var lines []string
			run := tsCaptureRun{
				start: time.Now().Add(-100000 * time.Second), step: step,
				fatal: func(args ...any) {
					require.Len(t, args, 1)
					lines = append(lines, fmt.Sprint(args[0]))
				},
			}
			run.check(true, "invalid_arguments")
			require.Empty(t, lines)
			run.check(false, "invalid_arguments")
			run.check(false, "scratch_cleanup")
			require.Equal(t, []string{fmt.Sprintf("AC106-REFUSE invalid_arguments step=%s elapsed=99999.999999", step)}, lines)
			require.Regexp(t, refusal, lines[0])
		})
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
