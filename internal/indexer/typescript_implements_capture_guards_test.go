package indexer

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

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
