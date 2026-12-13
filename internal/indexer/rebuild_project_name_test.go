package indexer

import (
	"context"
	"encoding/binary"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/search"
	"go.uber.org/zap"
)

func freezeProjectNameTestManifest(t *testing.T, src source.ContentSource, root, path, contents string) *rebuildInput {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(contents), 0o600))
	input, data, err := readRebuildInput(t.Context(), src, path, "manifest", 1024)
	require.NoError(t, err)
	require.Equal(t, contents, string(data))
	return &input
}

func captureProjectNameTest(t *testing.T, src *source.FilesystemSource, manifests map[string]*rebuildInput, req rebuildBuildRequest) (rebuildBuildRequest, error) {
	t.Helper()
	req.Root = src.FrozenRoot().Name()
	return captureRebuildBuildInputs(t.Context(), t.TempDir(), src, manifests, req, nil)
}

func TestRebuildProjectNameFrozenSelection(t *testing.T) {
	for _, tc := range []struct {
		name, goMod, packageJSON, want string
	}{
		{"go wins with exact bytes", "module example.com/Mix\xffCase\n", `{"name":"@org/widgets"}`, "Mix\xffCase"},
		{"short go name suppresses package", "module example.com/auth\n", `{"name":"@org/widgets"}`, ""},
		{"no go module uses package", "go 1.27\n", `{"name":"@org/widgets"}`, "widgets"},
		{"absent go mod uses package", "", `{"name":"@org/widgets"}`, "widgets"},
		{"both absent ignore checkout basename", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "checkoutbase")
			require.NoError(t, os.Mkdir(root, 0o700))
			src, err := source.NewFilesystemSource(root)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, src.Close()) })
			manifests := map[string]*rebuildInput{"go.mod": nil, "package.json": nil}
			if tc.goMod != "" {
				manifests["go.mod"] = freezeProjectNameTestManifest(t, src, root, "go.mod", tc.goMod)
			}
			if tc.packageJSON != "" {
				manifests["package.json"] = freezeProjectNameTestManifest(t, src, root, "package.json", tc.packageJSON)
			}
			if tc.goMod == "" && tc.packageJSON == "" {
				require.Equal(t, "checkoutbase", search.DetectProjectName(root))
			}
			req := rebuildBuildRequest{Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}}}
			bound, err := captureProjectNameTest(t, src, manifests, req)
			require.NoError(t, err)
			require.Equal(t, tc.want, bound.ProjectName)
			require.NotEqual(t, req.Witness.Recipe, bound.Witness.Recipe)
		})
	}
}

func TestRebuildProjectNameRefusesUnverified(t *testing.T) {
	root, src := rebuildInputFixture(t)
	pkg := freezeProjectNameTestManifest(t, src, root, "package.json", `{"name":"validfallback"}`)
	req := rebuildBuildRequest{Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{1}}}
	t.Run("missing evidence is not absence", func(t *testing.T) {
		bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"package.json": pkg}, req)
		require.ErrorIs(t, err, errRebuildProjectNameInput)
		require.Empty(t, bound)
	})
	t.Run("wrong root identity", func(t *testing.T) {
		bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"go.mod": pkg, "package.json": pkg}, req)
		require.ErrorIs(t, err, errRebuildProjectNameInput)
		require.Empty(t, bound)
	})
	t.Run("same length change refuses instead of falling back", func(t *testing.T) {
		goMod := freezeProjectNameTestManifest(t, src, root, "go.mod", "module example.com/oldname\n")
		require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/newname\n"), 0o600))
		bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"go.mod": goMod, "package.json": pkg}, req)
		require.ErrorIs(t, err, ErrBuildInputChanged)
		require.Empty(t, bound)
		require.NoError(t, os.Remove(filepath.Join(root, "go.mod")))
	})
	t.Run("symlink bytes are not file contents", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("creating a symlink requires a Windows privilege the test runner may not have")
		}
		freezeProjectNameTestManifest(t, src, root, "go-target", "module example.com/linkedname\n")
		require.NoError(t, os.Symlink("go-target", filepath.Join(root, "go.mod")))
		link, data, err := readRebuildInput(t.Context(), src, "go.mod", "manifest", 1024)
		require.NoError(t, err)
		require.Equal(t, "go-target", string(data))
		require.Equal(t, "linkedname", search.DetectProjectName(root))
		bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"go.mod": &link, "package.json": pkg}, req)
		require.NoError(t, err)
		require.Equal(t, "linkedname", bound.ProjectName)
		require.NotEmpty(t, bound.Witness.FrozenInputs)
	})
}

func TestRebuildCheckedManifestLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink requires a Windows privilege the test runner may not have")
	}
	const data = "module example.org/checked\n"
	for _, tc := range []struct {
		name, linkTarget string
		admitted         bool
		limit            int64
		want             error
	}{
		{"admitted", "manifests/module.txt", true, 1024, nil},
		{"no admitted identity", "manifests/module.txt", false, 1024, errRebuildResolverInputDenied},
		{"opaque target directory", "ignored/data", true, 1024, errRebuildResolverInputDenied},
		{"outside", "../outside", true, 1024, source.ErrOutsideRoot},
		{"dangling", "manifests/missing", true, 1024, errRebuildResolverNamespace},
		{"second link unsupported", "second", true, 1024, errRebuildResolverNamespace},
		{"over caller limit", "manifests/module.txt", true, 1, errRebuildCppCaptureLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, src := rebuildInputFixture(t)
			const targetPath = "manifests/module.txt"
			require.NoError(t, os.Mkdir(filepath.Join(root, "manifests"), 0o700))
			target := freezeProjectNameTestManifest(t, src, root, targetPath, data)
			require.NoError(t, os.Mkdir(filepath.Join(root, "ignored"), 0o700))
			require.NoError(t, os.Symlink("ignored/data", filepath.Join(root, "second")))
			require.NoError(t, os.Symlink(tc.linkTarget, filepath.Join(root, "go.mod")))
			link, _, err := readRebuildInput(ctx, src, "go.mod", "manifest", 1024)
			require.NoError(t, err)
			var ns rebuildResolverNamespace
			left := int64(rebuildCppRawLimit)
			for _, dir := range []string{".", "manifests"} {
				require.NoError(t, captureRebuildResolverDirectory(ctx, src.FrozenRoot(), dir, true,
					func(key string, _ fs.FileMode) (bool, error) { return key != "ignored", nil },
					&ns, &left, func(rebuildSidecarRow) error { return nil }))
			}
			require.NoError(t, ns.freeze())
			admitted := make(map[string]*rebuildInput)
			if tc.admitted {
				admitted[targetPath] = target
			}
			got, checked, row, err := readCheckedRebuildManifestLink(ctx, src, &ns, link, admitted, nil, tc.limit)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				require.Empty(t, got)
				require.Nil(t, checked)
				require.Empty(t, row)
				return
			}
			require.NoError(t, err)
			require.Equal(t, *target, got)
			require.Equal(t, data, string(checked))
			require.Equal(t, rebuildSidecarRow{Kind: rebuildFollowedManifest, Path: []byte("go.mod"), Present: true, Digest: target.Content}, row)
			require.NotEqual(t, link.Content, row.Digest)
		})
	}
}

func TestRebuildCheckoutManifestCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink requires a Windows privilege the test runner may not have")
	}
	const goMod = "module example.org/sharedname\n"
	const pkg = `{"name":"ignoredbygo","dependencies":{"alias":"npm:actual@1.0.0"}}`
	for _, reject := range []bool{false, true} {
		name := "shares the verified target bytes"
		if reject {
			name = "changed target refuses"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root, src := rebuildInputFixture(t)
			for _, leaf := range []struct{ key, contents string }{
				{"go.manifest", goMod}, {"npm.manifest", pkg}, {"a.go", "package main\n"}, {"main.ts", `import "alias/x"`},
			} {
				require.NoError(t, os.WriteFile(filepath.Join(root, leaf.key), []byte(leaf.contents), 0o600))
			}
			require.NoError(t, os.Symlink("go.manifest", filepath.Join(root, "go.mod")))
			require.NoError(t, os.Symlink("npm.manifest", filepath.Join(root, "package.json")))
			goTarget := filepath.Join(root, "go.manifest")
			stamp := time.Unix(1700000000, 0)
			require.NoError(t, os.Chtimes(goTarget, stamp, stamp))
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			lease := t.TempDir()
			digest, err := writeRebuildInputSidecar(ctx, lease, func(emit func(rebuildSidecarRow) error) error {
				nsBudget := int64(rebuildCppRawLimit)
				epoch, err := freezeRebuildCheckoutInputs(ctx, src.FrozenRoot(), nil, nil, &nsBudget,
					func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
						return idx.freezeRebuildCheckoutLeaf(ctx, src.FrozenRoot(), key, mode, member, nil, 1024, raw, emit)
					}, emit)
				if err != nil {
					return err
				}
				require.Len(t, epoch.files, 2)
				require.Equal(t, "a.go", epoch.files[0].Path)
				require.Equal(t, "main.ts", epoch.files[1].Path)
				require.Len(t, epoch.manifestTargets, 2)
				require.NotContains(t, epoch.admitted, "go.manifest")
				require.NotContains(t, epoch.admitted, "npm.manifest")
				if reject {
					// Preserve file identity, size and mtime so only the frozen
					// classification prefix can catch the change.
					require.NoError(t, os.WriteFile(goTarget, []byte("module example.org/editedname\n"), 0o600))
					require.NoError(t, os.Chtimes(goTarget, stamp, stamp))
					info, err := os.Lstat(goTarget)
					require.NoError(t, err)
					require.True(t, sameRebuildPathMetadata(info, epoch.manifestTargets["go.manifest"].info))
				}
				raw := int64(len(goMod) + len(pkg))
				selected, err := captureRebuildCheckoutResolverInputs(ctx, src, epoch, true, &raw, func(row rebuildSidecarRow) error {
					if row.Kind == rebuildGoManifestFact && string(row.Path) == "go.mod" {
						// The selector must use the exact bytes already read
						// and charged by the Go config path, not reopen them.
						require.NoError(t, os.Remove(filepath.Join(root, "go.manifest")))
					}
					return emit(row)
				})
				if !reject {
					require.NoError(t, err)
					require.Equal(t, "sharedname", selected)
					require.Zero(t, raw, "charge each logical manifest once")
				}
				return err
			})
			if reject {
				require.ErrorIs(t, err, ErrBuildInputChanged)
				require.Zero(t, digest)
				return
			}
			require.NoError(t, err)
			require.NoError(t, os.Remove(filepath.Join(root, "npm.manifest")))
			goFacts, _, err := openRebuildResolverConfigFacts(ctx, lease, digest)
			require.NoError(t, err)
			require.Equal(t, "example.org/sharedname", goFacts["go.mod"].RootClaim)
			require.Equal(t, rebuildDigest(blake3.Sum256([]byte(goMod))), goFacts["go.mod"].Digest)
			require.Empty(t, goFacts["go.mod"].OwnerModule, "the native strict Go probe stops at this link")
			ns, manifests, followed, err := openRebuildNpmManifestFacts(ctx, lease, digest)
			require.NoError(t, err)
			require.NotZero(t, followed)
			require.Equal(t, followed, manifests["package.json"].Digest)
			lookup := newRebuildNpmLookup(ctx, rebuildNpmInputs{
				namespace: ns, manifests: manifests, followedRoot: followed, isFile: func(_ context.Context, key string) (bool, error) {
					return ns.probeFile(key)
				}, matchDirs: func(context.Context, string, int) ([]string, error) {
					t.Fatal("fixture declares no workspace globs")
					return nil, nil
				},
			})
			got, err := lookup.rewrite("main.ts", "alias/x")
			require.NoError(t, err)
			require.Equal(t, "actual/x", got)
		})
	}
}

func TestRebuildCheckoutManifestTargetRefusals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating a symlink requires a Windows privilege the test runner may not have")
	}
	for _, tc := range []struct {
		name, target, link string
		deny               bool
		limit              int64
		want               error
	}{
		{"denied", "target", "target", true, 64, errRebuildResolverInputDenied},
		{"wrong spelling", "target", "Target", false, 64, errRebuildResolverNamespace},
		{"size skipped parser", "target.go", "target.go", false, 64, errRebuildResolverInputDenied},
		{"over cap", "target", "target", false, 1, errRebuildCppCaptureLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			root, src := rebuildInputFixture(t)
			require.NoError(t, os.WriteFile(filepath.Join(root, tc.target), []byte(strings.Repeat("x", 40)), 0o600))
			require.NoError(t, os.Symlink(tc.link, filepath.Join(root, "go.mod")))
			cfg := config.Default().Index
			cfg.MaxFileSize = 32
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			var flat *excludes.Matcher
			if tc.deny {
				flat = excludes.New([]string{tc.target})
			}
			raw := int64(rebuildCppRawLimit)
			epoch, err := freezeRebuildCheckoutInputs(ctx, src.FrozenRoot(), flat, nil, &raw,
				func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
					require.False(t, tc.deny && key == tc.target, "denied target must not be classified")
					return idx.freezeRebuildCheckoutLeaf(ctx, src.FrozenRoot(), key, mode, member, nil, 1024, raw, emit)
				}, func(rebuildSidecarRow) error { return nil })
			require.NoError(t, err)
			require.Empty(t, epoch.files)
			m, err := readCheckedRebuildRootManifest(ctx, src, epoch, "go.mod", tc.limit)
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, m)
		})
	}
}

func TestRebuildProjectNameRecipeRequest(t *testing.T) {
	ctx := t.Context()
	root, src := rebuildInputFixture(t)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1024, Incarnation: rebuildTestIncarnation,
		Bounds:  rebuildTransformBounds{CaptureBytes: 10, FileBytes: 1024},
		Witness: store_pebble.Witness{Stage: store_pebble.StageManifest, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}},
	}
	bind := func(name string) rebuildBuildRequest {
		goMod := freezeProjectNameTestManifest(t, src, root, "go.mod", "module example.com/"+name+"\n")
		bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"go.mod": goMod}, req)
		require.NoError(t, err)
		require.Equal(t, name, bound.ProjectName)
		return bound
	}
	bound := bind("Mixed\xffCase")
	_, err := captureProjectNameTest(t, src, nil, bound)
	require.ErrorIs(t, err, errRebuildBuildWire, "must not fold the name into the recipe twice")
	lease := t.TempDir()
	cfg := config.Default().Index
	require.ErrorIs(t, writeRebuildBuildRequest(ctx, lease, req, cfg, nil), errRebuildBuildWire, "unbound requests must refuse")
	require.NoError(t, writeRebuildBuildRequest(ctx, lease, bound, cfg, nil))

	// The staged parse root can stay the same when only a non-admitted
	// project-name manifest changes. The bound recipe must still distinguish it.
	changed := bind("AnotherName")
	require.Equal(t, bound.Witness.Input, changed.Witness.Input)
	require.NotEqual(t, bound.Witness.Recipe, changed.Witness.Recipe)
	require.NotEqual(t, bound.Witness.Version(), changed.Witness.Version())
	require.Equal(t, "AnotherName", search.DetectProjectName(root))
	got, _, err := readRebuildBuildRequest(ctx, lease)
	require.NoError(t, err)
	require.Equal(t, "Mixed\xffCase", got.ProjectName)
	require.Equal(t, req.Witness.Recipe, got.BaseRecipe)
	require.Equal(t, bound.Witness.Version(), got.Witness.Version())

	// A changed name with the old witness refuses at the owner and child
	// boundaries, without requiring the child to open the live source.
	bound.ProjectName = changed.ProjectName
	badLease := t.TempDir()
	badPath := filepath.Join(badLease, rebuildRequestName)
	require.ErrorIs(t, writeRebuildBuildRequest(ctx, badLease, bound, cfg, nil), errRebuildBuildWire)
	_, err = os.Stat(badPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	f, err := os.Create(badPath)
	require.NoError(t, err)
	encodeErr := gob.NewEncoder(f).Encode(&bound)
	require.NoError(t, f.Close())
	require.NoError(t, encodeErr)
	_, inputs, err := readRebuildBuildRequest(ctx, badLease)
	require.ErrorIs(t, err, errRebuildBuildWire)
	require.Empty(t, inputs)
}

func TestRebuildBuildRefusesTrackedRepos(t *testing.T) {
	ctx := t.Context()
	root, src := rebuildInputFixture(t)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1024, Incarnation: rebuildTestIncarnation,
		Bounds:  rebuildTransformBounds{CaptureBytes: 10, FileBytes: 1024},
		Witness: store_pebble.Witness{Stage: store_pebble.StageManifest, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}},
	}
	bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"go.mod": nil, "package.json": nil}, req)
	require.NoError(t, err)
	bound.TrackedRepos = []string{"other/repo"}
	lease := t.TempDir()
	_, err = captureProjectNameTest(t, src, nil, bound)
	require.ErrorIs(t, err, errRebuildCrossRepoUnavailable)
	require.ErrorIs(t, writeRebuildBuildRequest(ctx, lease, bound, config.Default().Index, nil), errRebuildCrossRepoUnavailable)
	request := filepath.Join(lease, rebuildRequestName)
	_, err = os.Stat(request)
	require.ErrorIs(t, err, os.ErrNotExist)
	file, err := os.Create(request)
	require.NoError(t, err)
	err = gob.NewEncoder(file).Encode(bound)
	require.NoError(t, file.Close())
	require.NoError(t, err)
	_, inputs, err := readRebuildBuildRequest(ctx, lease)
	require.ErrorIs(t, err, errRebuildCrossRepoUnavailable)
	require.Empty(t, inputs)
	refusal := buildRefusal(err)
	require.Equal(t, errRebuildCrossRepoUnavailable, rebuildFailureKinds[int(refusal.Refusal)-1])
}

func TestRebuildFrozenPlaceholderPolicy(t *testing.T) {
	ctx := t.Context()
	root, src := rebuildInputFixture(t)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1024, Incarnation: rebuildTestIncarnation,
		Bounds:  rebuildTransformBounds{CaptureBytes: 10, FileBytes: 1024},
		Witness: store_pebble.Witness{Stage: store_pebble.StageManifest, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}},
	}
	manifests := map[string]*rebuildInput{"go.mod": nil, "package.json": nil}
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "0")
	disabled, err := captureProjectNameTest(t, src, manifests, req)
	require.NoError(t, err)
	require.True(t, disabled.SkipPlaceholderSources)
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "false") // only literal 0 disables native
	enabled, err := captureProjectNameTest(t, src, manifests, req)
	require.NoError(t, err)
	require.False(t, enabled.SkipPlaceholderSources)
	require.Equal(t, disabled.Witness.Input, enabled.Witness.Input)
	require.NotEqual(t, disabled.Witness.Version(), enabled.Witness.Version())
	lease := t.TempDir()
	require.NoError(t, writeRebuildBuildRequest(ctx, lease, disabled, config.Default().Index, nil))
	replay, _, err := readRebuildBuildRequest(ctx, lease)
	require.NoError(t, err)
	require.True(t, replay.SkipPlaceholderSources)
	replay.SkipPlaceholderSources = false
	require.ErrorIs(t, replay.checkProjectRecipe(), errRebuildBuildWire)
}

func TestRebuildFrozenExternalCallSynthesis(t *testing.T) {
	ctx := t.Context()
	root, src := rebuildInputFixture(t)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1024, Incarnation: rebuildTestIncarnation,
		Bounds:  rebuildTransformBounds{CaptureBytes: 10, FileBytes: 1024},
		Witness: store_pebble.Witness{Stage: store_pebble.StageManifest, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}},
	}
	manifests := map[string]*rebuildInput{"go.mod": nil, "package.json": nil}
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	on, off := true, false
	versions := make(map[bool]store_pebble.HeadDigest)
	for _, tc := range []struct {
		name    string
		setting *bool
		env     string
		want    bool
	}{
		{name: "unset defaults on", want: true},
		{name: "explicit off", setting: &off},
		{name: "explicit on", setting: &on, want: true},
		{name: "zero overrides on", setting: &on, env: "0"},
		{name: "one overrides off", setting: &off, env: "1", want: true},
		{name: "mixed case true overrides off", setting: &off, env: "TrUe", want: true},
		{name: "nonempty unrecognized override disables", setting: &on, env: " true "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", tc.env)
			cfg := config.Default().Index
			cfg.SynthesizeExternalCalls = tc.setting
			owner := &Indexer{config: cfg}
			input := req
			require.NoError(t, owner.freezeRebuildBuildConfig(&input))
			bound, err := captureProjectNameTest(t, src, manifests, input)
			require.NoError(t, err)
			require.Equal(t, tc.want, bound.ExternalCallsEnabled)
			version := bound.Witness.Version()
			if same, ok := versions[tc.want]; ok {
				require.Equal(t, same, version, "only the effective setting belongs in the recipe")
			}
			versions[tc.want] = version

			if tc.want {
				t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "0")
			} else {
				t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "1")
			}
			lease := t.TempDir()
			require.NoError(t, writeRebuildBuildRequest(ctx, lease, bound, cfg, nil))
			got, _, err := readRebuildBuildRequest(ctx, lease)
			require.NoError(t, err)
			require.Equal(t, version, got.Witness.Version())
			require.Equal(t, tc.want, got.ExternalCallsEnabled)

			if tc.setting != nil {
				return
			}
			got.ExternalCallsEnabled = false
			badLease := t.TempDir()
			require.ErrorIs(t, writeRebuildBuildRequest(ctx, badLease, got, cfg, nil), errRebuildBuildWire)
			badPath := filepath.Join(badLease, rebuildRequestName)
			_, err = os.Stat(badPath)
			require.ErrorIs(t, err, os.ErrNotExist)
			f, err := os.Create(badPath)
			require.NoError(t, err)
			encodeErr := gob.NewEncoder(f).Encode(got)
			require.NoError(t, f.Close())
			require.NoError(t, encodeErr)
			_, _, err = readRebuildBuildRequest(ctx, badLease)
			require.ErrorIs(t, err, errRebuildBuildWire)
		})
	}
	require.Len(t, versions, 2)
	require.NotEqual(t, versions[false], versions[true], "opposite settings must not reuse the same build")
}

func TestRebuildCloneCutoffRecipe(t *testing.T) {
	ctx := t.Context()
	root, src := rebuildInputFixture(t)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1024, Incarnation: rebuildTestIncarnation,
		Bounds:  rebuildTransformBounds{CaptureBytes: 10, FileBytes: 1024},
		Witness: store_pebble.Witness{Stage: store_pebble.StageManifest, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}},
	}
	configAt := func(cutoff float64) config.IndexConfig {
		cfg := config.Default().Index
		cfg.Coverage.Clones.Threshold = cutoff
		return cfg
	}
	bind := func(cutoff float64) rebuildBuildRequest {
		input := req
		var err error
		input.Config, err = json.Marshal(configAt(cutoff))
		require.NoError(t, err)
		bound, err := captureProjectNameTest(t, src, map[string]*rebuildInput{"go.mod": nil, "package.json": nil}, input)
		require.NoError(t, err)
		return bound
	}
	defaults := bind(0)
	require.Equal(t, defaults.Witness.Version(), bind(clones.DefaultThreshold).Witness.Version())
	require.Equal(t, bind(1).Witness.Version(), bind(2).Witness.Version(), "native maximum is 1")
	strict := bind(0.95)
	require.Equal(t, defaults.Witness.Input, strict.Witness.Input)
	require.Equal(t, defaults.Witness.FrozenInputs, strict.Witness.FrozenInputs)
	require.NotEqual(t, defaults.Witness.Version(), strict.Witness.Version())

	lease := t.TempDir()
	require.ErrorIs(t, writeRebuildBuildRequest(ctx, lease, strict, configAt(0), nil), errRebuildBuildWire)
	_, err := os.Stat(filepath.Join(lease, rebuildRequestName))
	require.ErrorIs(t, err, os.ErrNotExist, "changed cutoff must refuse before creating a request")
	require.NoError(t, writeRebuildBuildRequest(ctx, lease, strict, configAt(0.95), nil))
	got, _, err := readRebuildBuildRequest(ctx, lease)
	require.NoError(t, err)
	require.Equal(t, strict.Witness.Version(), got.Witness.Version())
	threshold, err := got.recipeCloneThreshold()
	require.NoError(t, err)
	require.Equal(t, 0.95, threshold)

	// A stale raw request can bypass the owner writer, not the child check.
	got.Config = defaults.Config
	badLease := t.TempDir()
	f, err := os.Create(filepath.Join(badLease, rebuildRequestName))
	require.NoError(t, err)
	encodeErr := gob.NewEncoder(f).Encode(got)
	require.NoError(t, f.Close())
	require.NoError(t, encodeErr)
	_, inputs, err := readRebuildBuildRequest(ctx, badLease)
	require.ErrorIs(t, err, errRebuildBuildWire)
	require.Empty(t, inputs)
}

func TestRebuildProjectRecipeIsolationVersion(t *testing.T) {
	req := rebuildBuildRequest{BaseRecipe: store_pebble.HeadDigest{1}, Witness: store_pebble.Witness{FrozenInputs: store_pebble.HeadDigest{2}}}
	// Pin both versions so a one-sided change does not pass.
	require.Equal(t, 16, resolver.ResolutionSemanticsVersion)
	// Independent byte pin for the v26 recipe at threshold 0.5. The two
	// preceding zero bytes are the default placeholder and external flags.
	want := []byte("gortex/rebuild/project-name/v26\x00tracked-set:0\x00dependency-exports:ABSENT\x00\x00\x00\x3f\xe0\x00\x00\x00\x00\x00\x00")
	frozen, base := [32]byte{2}, [32]byte{1}
	want = append(want, frozen[:]...)
	want = append(want, base[:]...)
	require.Equal(t, store_pebble.HeadDigest(blake3.Sum256(want)), req.projectRecipe(0.5))
}

func TestRebuildJSTSRecipeIdentity(t *testing.T) {
	// Pin the resolver semantics alongside the v26 recipe below. Update
	// the pair together when this linker contract changes.
	require.Equal(t, 16, resolver.ResolutionSemanticsVersion, "review the rebuild recipe when resolver semantics change")
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	const raw = `{"compilerOptions":{"paths":{"@f":["./lib/f.ts"]}}}`
	for _, tc := range []struct {
		name, source string
		paths        bool
	}{
		{"paths", "import { F } from '@f'; F();", true},
		{"noConfig", "export function F() {}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, src := rebuildInputFixture(t)
			input := store_pebble.HeadDigest(blake3.Sum256([]byte(tc.source)))
			lease := t.TempDir()
			base := store_pebble.HeadDigest{2}
			var rows []byte
			bound, err := sealRebuildBuildInputs(t.Context(), lease, src, rebuildBuildRequest{
				Root: root, Witness: store_pebble.Witness{Recipe: base},
			}, func(_ *int64, emit func(rebuildSidecarRow) error) (string, store_pebble.HeadDigest, error) {
				if !tc.paths {
					return "fixture", input, nil
				}
				config, err := tsalias.ParseFrozenAliasConfig([]byte(raw))
				require.NoError(t, err)
				digest := blake3.Sum256([]byte(raw))
				row, err := rebuildTSAliasConfigSidecarRow(rebuildTSAliasFact{
					Kind: rebuildTSAliasConfig, Path: "tsconfig.json", Present: true, Digest: digest, Config: config, CallAliases: tsalias.ParseFrozenCallAliases([]byte(raw)),
				})
				require.NoError(t, err)
				// Independently encode the config row: tag 12, base64 path,
				// a decimal digest array and one concrete paths substitution.
				digestJSON, err := json.Marshal(digest)
				require.NoError(t, err)
				rows = fmt.Appendf(nil, `{"kind":12,"path":"dHNjb25maWcuanNvbg==","present":true,"digest":%s,"config":{"alias":{"BaseURL":"","Entries":[{"AliasPrefix":"@f","AliasSuffix":"","TargetPrefix":"./lib/f.ts","TargetSuffix":"","Targets":[{"Prefix":"./lib/f.ts","Suffix":""}],"HasWildcard":false}]},"call_aliases":{"Paths":{"@f":"./lib/f.ts"}}}}`+"\n", digestJSON)
				return "fixture", input, emit(row)
			})
			require.NoError(t, err)
			model := func(domain, header string) (w store_pebble.Witness) {
				w = store_pebble.Witness{Input: input, PlatformCatalogRevision: graph.PlatformCatalogRevision}
				if tc.paths {
					w.FrozenInputs = blake3.Sum256(append([]byte(header), rows...))
				}
				b := []byte(domain + "\x00tracked-set:0\x00dependency-exports:ABSENT\x00\x00\x00semantic:off\x00resolver-lsp:off\x00")
				b = binary.BigEndian.AppendUint64(b, math.Float64bits(0.82))
				b = append(b, w.FrozenInputs[:]...)
				b = append(b, base[:]...)
				w.Recipe = blake3.Sum256(append(b, "fixture"...))
				return w
			}
			// A complete serving head can skip rebuild only when its version
			// equals the requested version. Keep the current sidecar and all
			// other inputs identical to isolate the recipe change.
			old := model("gortex/rebuild/project-name/v16", "gortex/build-inputs/v3\n")
			require.NotEqual(t, old.Version(), bound.Witness.Version(), "v16 serving head must not be reused")
			require.NotEqual(t, old.Recipe, bound.Witness.Recipe)
			oldV18 := model("gortex/rebuild/project-name/v18", "gortex/build-inputs/v3\n")
			require.NotEqual(t, oldV18.Version(), bound.Witness.Version(), "v18 serving head must not be reused")
			require.NotEqual(t, oldV18.Recipe, bound.Witness.Recipe)

			oldV19 := model("gortex/rebuild/project-name/v19", "gortex/build-inputs/v3\n")
			require.NotEqual(t, oldV19.Version(), bound.Witness.Version(), "v19 serving head must not be reused")
			require.NotEqual(t, oldV19.Recipe, bound.Witness.Recipe)

			oldV20 := model("gortex/rebuild/project-name/v20", "gortex/build-inputs/v3\n")
			require.NotEqual(t, oldV20.Version(), bound.Witness.Version(), "v20 serving head must not be reused")
			require.NotEqual(t, oldV20.Recipe, bound.Witness.Recipe)

			oldV21 := model("gortex/rebuild/project-name/v21", "gortex/build-inputs/v3\n")
			require.NotEqual(t, oldV21.Version(), bound.Witness.Version(), "v21 serving head must not be reused")
			require.NotEqual(t, oldV21.Recipe, bound.Witness.Recipe)

			oldV22 := model("gortex/rebuild/project-name/v22", "gortex/build-inputs/v3\n")
			require.NotEqual(t, oldV22.Version(), bound.Witness.Version(), "v22 serving head must not be reused")
			require.NotEqual(t, oldV22.Recipe, bound.Witness.Recipe)

			oldV24 := model("gortex/rebuild/project-name/v24", "gortex/build-inputs/v3\n")
			require.NotEqual(t, oldV24.Version(), bound.Witness.Version(), "v24 serving head must not be reused")
			require.NotEqual(t, oldV24.Recipe, bound.Witness.Recipe)

			want := model("gortex/rebuild/project-name/v26", "gortex/build-inputs/v3\n")
			require.Equal(t, want.Input, bound.Witness.Input)
			require.Equal(t, want.FrozenInputs, bound.Witness.FrozenInputs)
			require.Equal(t, want.Recipe, bound.Witness.Recipe, "review resolver semantics when the rebuild recipe changes")
			for _, domain := range []string{"gortex/rebuild/project-name/v12", "gortex/rebuild/project-name/v13"} {
				old := model(domain, "gortex/build-inputs/v1\n")
				require.NotEqual(t, old.Recipe, bound.Witness.Recipe)
				require.NotEqual(t, old.Version(), bound.Witness.Version())
			}
			oldRecipe := model("gortex/rebuild/project-name/v25", "gortex/build-inputs/v3\n")
			require.Equal(t, oldRecipe.Input, bound.Witness.Input)
			require.Equal(t, oldRecipe.FrozenInputs, bound.Witness.FrozenInputs)
			require.NotEqual(t, oldRecipe.Version(), bound.Witness.Version(), "the v25 head cannot take the equal-version fast path")
			if tc.paths {
				// Hold the recipe domain and other inputs fixed. routeOwner.begin
				// compares these exact Witness.Version values, not FrozenInputs.
				legacyRows, _, found := strings.Cut(string(rows), `,"call_aliases":`)
				require.True(t, found)
				old := []byte("gortex/build-inputs/v2\n" + legacyRows + "}}\n")
				prior := bound
				prior.Witness.FrozenInputs = blake3.Sum256(old)
				prior.Witness.Recipe = prior.projectRecipe(0.82)
				require.Equal(t, bound.Witness.Input, prior.Witness.Input)
				require.NotEqual(t, prior.Witness.Version(), bound.Witness.Version(), "v2 inputs cannot take routeOwner's equal-version fast path")
				old = append([]byte("gortex/build-inputs/v1\n"), rows...)
				writeFile(t, filepath.Join(lease, rebuildInputSidecarName), string(old))
				require.ErrorContains(t, visitRebuildInputSidecar(t.Context(), lease, blake3.Sum256(old), func(rebuildSidecarRow) error {
					t.Fatal("visited a v1 row")
					return nil
				}), "sidecar format")
			}
		})
	}
}
