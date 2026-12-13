package indexer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestRebuildRouteCheckedRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the live rebuild route is not supported on Windows")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	builderGit(t, root, "init", "-b", "trial")
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.ts"), []byte("export function LifecycleTarget() { return 7; }\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "extra.js"), []byte("export function LifecycleJS() { return 9; }\n"), 0o600))
	builderGit(t, root, "add", "--", "extra.js", "main.ts")
	builderGit(t, root, "-c", "user.name=Gortex", "-c", "user.email=gortex@example.invalid", "commit", "-qm", "source")
	identity, err := ObserveRebuildCheckout(ctx, root)
	require.NoError(t, err)
	require.Equal(t, "refs/heads/trial", identity.Ref)
	require.Equal(t, builderGit(t, root, "rev-parse", "HEAD"), identity.Commit)
	root = identity.Root
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(root, alias))
	aliased, err := ObserveRebuildCheckout(ctx, alias)
	require.NoError(t, err)
	require.Equal(t, identity, aliased)
	nested := filepath.Join(root, "nested")
	require.NoError(t, os.Mkdir(nested, 0o700))
	_, err = ObserveRebuildCheckout(ctx, nested)
	require.ErrorIs(t, err, store_pebble.ErrStaleBase)
	require.NoError(t, os.Remove(nested))
	state, leases := t.TempDir(), t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	args := []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}
	logger, cfg := zap.NewNop(), config.Default().Index
	t.Setenv(config.LocalTemporalOptInEnv, "true")
	require.NoError(t, os.Mkdir(filepath.Join(root, ".gortex"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".gortex", "temporal-allowlist.yaml"), []byte("env_helpers: [CheckoutHelper]\n"), 0o600))
	cfg.Grammars = []config.GrammarSpec{{}} // ignored, with a warning during registration

	t.Run("worker request matches independent capture", func(t *testing.T) {
		requestLeases := t.TempDir()
		var got rebuildBuildRequest
		var gotInputs []rebuildInput
		var parseDir string
		route, err := store_pebble.OpenLiveRoute(t.TempDir(), identity, func(ctx context.Context, headDir string, w store_pebble.Witness) error {
			// Checked publication runs while the worker's input lease is still live.
			entries, err := os.ReadDir(requestLeases)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			lease := filepath.Join(requestLeases, entries[0].Name())
			parseDir = filepath.Join(lease, "parse")
			got, gotInputs, err = readRebuildBuildRequest(ctx, lease)
			if err != nil {
				return err
			}
			return VerifyRebuildFrozenInputs(ctx, headDir, w)
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, route.Stop()) })
		require.NoError(t, StartRebuildRoute(ctx, route, root, cfg, logger, exe, args, requestLeases))
		require.NotEmpty(t, parseDir, "the route reached checked publication")

		src, err := source.NewFilesystemSource(root)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, src.Close()) })
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		languages.RegisterCustomGrammars(reg, cfg.Grammars, logger)
		languages.RegisterExtractorPlugins(reg, cfg.ExtractorPlugins, logger)
		languages.RegisterFallbackChunkers(reg, cfg.FallbackChunkers, logger)
		idx := &Indexer{registry: reg, config: cfg, logger: logger, transforms: newTransformPipeline(cfg.Transforms, reg, logger)}
		flat := excludes.NewWithIncludes(effectiveExcludePatterns(cfg.Exclude), cfg.Include)
		policy := freezeRebuildParsePolicy(src.FrozenRoot().Name(), cfg)
		base, err := idx.rebuildRouteRecipe(policy)
		require.NoError(t, err)
		req := newRebuildRouteRequest(src.FrozenRoot().Name(), policy, base)
		require.NoError(t, idx.captureRebuildCheckout(ctx, src, req, flat, true, t.TempDir(), func(_ string, bound rebuildBuildRequest, inputs []rebuildInput) error {
			want := completeRebuildRouteRequest(bound, inputs, got.Incarnation, parseDir)
			// The wire writer supplies the file count and re-encodes the same config.
			want.Files = len(inputs)
			require.Equal(t, want, got)
			require.Equal(t, inputs, gotInputs)
			return nil
		}))
	})

	var checkedDir string
	checks := 0
	open := func(t *testing.T) *store_pebble.LiveRoute {
		t.Helper()
		r, err := store_pebble.OpenLiveRoute(state, identity, func(ctx context.Context, dir string, w store_pebble.Witness) error {
			checkedDir = dir
			checks++
			return VerifyRebuildFrozenInputs(ctx, dir, w)
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Stop()) })
		return r
	}
	read := func(r *store_pebble.LiveRoute) (store_pebble.Witness, store_pebble.PublicationID) {
		t.Helper()
		snap, release, err := r.Pin(identity)
		require.NoError(t, err)
		defer release()
		defer func() { require.NoError(t, snap.Close()) }()
		w, id, err := snap.PublicationWithID()
		require.NoError(t, err)
		require.NotZero(t, id)
		require.Equal(t, store_pebble.FullProfile, w.Profile)
		require.Equal(t, store_pebble.StageSearch, w.Stage)
		require.NotNil(t, w.Contracts)
		require.NotNil(t, w.Relations)
		require.True(t, w.UsesGitIgnorePolicy)
		require.NotZero(t, w.FrozenInputs)
		require.Len(t, snap.FindNodesByName("LifecycleTarget"), 1)
		require.Len(t, snap.FindNodesByName("LifecycleJS"), 1)
		require.NoError(t, snap.ReadError())
		return w, id
	}
	assertNoLease := func() {
		t.Helper()
		entries, err := os.ReadDir(leases)
		require.NoError(t, err)
		require.Empty(t, entries)
	}
	assertRefused := func(t *testing.T, r *store_pebble.LiveRoute, observed store_pebble.RouteCheckoutIdentity, cause error) {
		t.Helper()
		snap, release, err := r.Pin(observed)
		if release != nil {
			defer release()
		}
		if snap != nil {
			defer snap.Close()
		}
		require.ErrorIs(t, err, cause)
		require.Nil(t, snap)
		require.Nil(t, release)
	}
	earlier := func(seed store_pebble.HeadDigest) store_pebble.HeadDigest {
		seed[0] ^= 1
		return seed
	}
	var events []int
	observeProcess := func(pid int, started bool) {
		if !started {
			pid = -pid
		}
		events = append(events, pid)
	}
	r := open(t)
	var firstErr error
	require.NotPanics(t, func() {
		firstErr = startRebuildRoute(ctx, r, root, cfg, nil, exe, []string{"-test.run=^TestRebuildRouteLateExitChild$", "--"}, leases, earlier, observeProcess)
	}, "an omitted logger uses the no-op logger")
	require.NoError(t, firstErr)
	require.Len(t, events, 2)
	require.Positive(t, events[0])
	require.Equal(t, -events[0], events[1], "wait reaped the started process")
	old, oldID := read(r)
	require.NoError(t, r.Stop())
	oldDir := checkedDir
	oldSidecar := retainedRebuildInputPath(oldDir, rebuildDigest(old.FrozenInputs))
	oldBytes, err := os.ReadFile(oldSidecar)
	require.NoError(t, err)
	assertNoLease()

	// Replay the same earlier build policy. Capture is needed to compare it,
	// but the worker offer and creation of a new publication are forbidden.
	events = nil
	checks = 0
	r = open(t)
	require.NoError(t, startRebuildRoute(ctx, r, alias, cfg, logger, exe, args, leases, earlier, observeProcess))
	require.Empty(t, events)
	require.Equal(t, 1, checks, "the persisted checked publication was verified on reopen")
	warm, warmID := read(r)
	require.Equal(t, old, warm)
	require.Equal(t, oldID, warmID)
	assertNoLease()
	require.NoError(t, r.Stop())

	// Registration runs after opening the source but before freezing policy.
	// Repoint the alias only across that read, then restore it for later observations.
	redirect, restore := alias+".redirect", alias+".restore"
	require.NoError(t, os.Symlink(t.TempDir(), redirect))
	require.NoError(t, os.Symlink(root, restore))
	core, _ := observer.New(zap.WarnLevel)
	aliasedLogger := zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
		if entry.Message == "custom grammar: skipped — language, library and extensions are all required" {
			return os.Rename(redirect, alias)
		}
		return nil
	}))
	restoreAlias := func(seed store_pebble.HeadDigest) store_pebble.HeadDigest {
		if err := os.Rename(restore, alias); err != nil {
			t.Error(err)
		}
		return seed
	}

	// The current recipe starts an actual subprocess. Hold its parent before
	// receiving any offers, while a read tries to pin the earlier head.
	r = open(t)
	started, exited := make(chan int, 1), make(chan int, 1)
	resume := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- startRebuildRoute(ctx, r, alias, cfg, aliasedLogger, exe, args, leases, restoreAlias, func(pid int, start bool) {
			if !start {
				exited <- pid
				return
			}
			started <- pid
			select {
			case <-resume:
			case <-ctx.Done():
			}
		})
	}()
	var pid int
	select {
	case pid = <-started:
	case err := <-done:
		t.Fatalf("startup returned before the new process started: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Positive(t, pid)
	require.NoFileExists(t, redirect, "registration must have repointed the alias before policy capture")
	assertRefused(t, r, identity, store_pebble.ErrStaleBase)
	entries, err := os.ReadDir(leases)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	request, inputs, err := readRebuildBuildRequest(ctx, filepath.Join(leases, entries[0].Name()))
	require.NoError(t, err)
	require.Equal(t, []string{"CheckoutHelper"}, request.Policy.TemporalEnvHelpers)
	require.Len(t, inputs, 2)
	require.Len(t, request.Recipes, 2)
	require.NotZero(t, request.Recipes["javascript"])
	require.NotZero(t, request.Recipes["typescript"])
	require.NotEqual(t, request.Recipes["javascript"], request.Recipes["typescript"])
	require.Equal(t, old.Input, request.Witness.Input)
	require.NotEqual(t, old.Recipe, request.Witness.Recipe)
	gotBytes, err := os.ReadFile(oldSidecar)
	require.NoError(t, err)
	require.Equal(t, oldBytes, gotBytes)
	close(resume)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case got := <-exited:
		require.Equal(t, pid, got, "startup returned after waiting for the current worker")
	default:
		t.Fatal("worker exit not observed")
	}
	current, currentID := read(r)
	require.Equal(t, request.Witness.Recipe, current.Recipe)
	require.NotEqual(t, old.Recipe, current.Recipe)
	require.NotEqual(t, old.Version(), current.Version())
	require.NotEqual(t, oldID, currentID)
	require.Equal(t, old.Input, current.Input)
	require.Equal(t, old.FrozenInputs, current.FrozenInputs)
	t.Logf("same source %x frozen %x; earlier recipe %x version %x publication %x; current recipe %x version %x publication %x",
		old.Input, old.FrozenInputs, old.Recipe, old.Version(), oldID, current.Recipe, current.Version(), currentID)
	gotBytes, err = os.ReadFile(oldSidecar)
	require.NoError(t, err)
	require.Equal(t, oldBytes, gotBytes)
	assertNoLease()

	// Change the ref without changing the captured source or commit.
	builderGit(t, root, "switch", "-c", "moved")
	moved, err := ObserveRebuildCheckout(ctx, root)
	require.NoError(t, err)
	require.Equal(t, "refs/heads/moved", moved.Ref)
	require.Equal(t, identity.Commit, moved.Commit)
	assertRefused(t, r, moved, store_pebble.ErrStaleBase)
	builderGit(t, root, "switch", "trial")
	require.NoError(t, r.Stop())

	currentSidecar := retainedRebuildInputPath(checkedDir, rebuildDigest(current.FrozenInputs))
	currentBytes, err := os.ReadFile(currentSidecar)
	require.NoError(t, err)
	t.Run("input_lease", func(t *testing.T) {
		r := open(t)
		events = nil
		checks = 0
		missing := filepath.Join(leases, "missing")
		err := startRebuildRoute(ctx, r, root, cfg, logger, exe, args, missing, nil, observeProcess)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.NotErrorIs(t, err, store_pebble.ErrStaleBase)
		assertRefused(t, r, identity, os.ErrNotExist)
		require.Equal(t, 1, checks)
		require.Empty(t, events)
		require.NoError(t, r.Stop())
	})
	t.Run("retained_sidecar", func(t *testing.T) {
		corrupt := bytes.Clone(currentBytes)
		corrupt[len(corrupt)-1] ^= 1
		require.NoError(t, os.WriteFile(currentSidecar, corrupt, 0o600))
		t.Cleanup(func() { require.NoError(t, os.WriteFile(currentSidecar, currentBytes, 0o600)) })
		r := open(t)
		events = nil
		err := startRebuildRoute(ctx, r, root, cfg, logger, exe, args, leases, nil, observeProcess)
		require.ErrorIs(t, err, errRebuildInputSidecar)
		require.ErrorContains(t, err, "sidecar byte digest")
		assertRefused(t, r, identity, errRebuildInputSidecar)
		require.Empty(t, events)
		stillCorrupt, err := os.ReadFile(currentSidecar)
		require.NoError(t, err)
		require.Equal(t, corrupt, stillCorrupt)
		require.NoError(t, r.Stop())
	})
	t.Run("stalled_final_git", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		// Only the final observation sees the stall: the full candidate check
		// arms it, just before the catalog reaches its ready-to-write point.
		fixture := t.TempDir()
		arm := filepath.Join(fixture, "arm")
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		stall, signal := filepath.Join(fixture, "stall"), filepath.Join(fixture, "signal")
		require.NoError(t, exec.CommandContext(ctx, "mkfifo", stall, signal).Run())
		gate, err := os.OpenFile(signal, os.O_RDWR, 0)
		require.NoError(t, err)
		defer gate.Close()
		t.Setenv("PATH", fixture+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GORTEX_TEST_REAL_GIT", realGit)
		t.Setenv("GORTEX_TEST_STALL_ARM", arm)
		t.Setenv("GORTEX_TEST_STALL_FIFO", stall)
		t.Setenv("GORTEX_TEST_STALL_SIGNAL", signal)
		// cat inherits Git's output pipes and blocks opening a FIFO with no
		// writer. Killing the shell alone therefore cannot give exec EOF.
		require.NoError(t, os.WriteFile(filepath.Join(fixture, "git"), []byte(`#!/bin/sh
if [ "$3" = symbolic-ref ] && [ -f "$GORTEX_TEST_STALL_ARM" ]; then
  cat "$GORTEX_TEST_STALL_FIFO" &
  printf '%s %s\n' "$!" "${GIT_NO_LAZY_FETCH:-unset}" > "$GORTEX_TEST_STALL_SIGNAL"
  wait
fi
exec "$GORTEX_TEST_REAL_GIT" "$@"
`), 0o700))
		route, err := store_pebble.OpenLiveRoute(state, identity, func(ctx context.Context, dir string, w store_pebble.Witness) error {
			if err := VerifyRebuildFrozenInputs(ctx, dir, w); err != nil {
				return err
			}
			if w.Recipe != current.Recipe {
				return os.WriteFile(arm, nil, 0o600)
			}
			return nil
		})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, route.Stop()) })

		independent, err := store_pebble.OpenHead(filepath.Join(t.TempDir(), "head"), rebuildTestIncarnation, store_pebble.FullProfile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, independent.Close()) })
		manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), []store_pebble.ManifestFile{{
			Path: "independent.go", Language: "go", Kind: 'f', Size: 1, Content: store_pebble.HeadDigest{3}, Extractor: store_pebble.HeadDigest{4},
		}}, store_pebble.Witness{
			Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest,
		}, rebuildTestIncarnation)
		require.NoError(t, err)

		result := make(chan error, 1)
		go func() { result <- startRebuildRoute(ctx, route, root, cfg, logger, exe, args, leases, earlier, nil) }()
		type stalledGit struct {
			pid    int
			noLazy string
			err    error
		}
		stallEntered := make(chan stalledGit, 1)
		go func() {
			var got stalledGit
			_, got.err = fmt.Fscan(gate, &got.pid, &got.noLazy)
			stallEntered <- got
		}()
		var held stalledGit
		select {
		case held = <-stallEntered:
		case err := <-result:
			t.Fatalf("final Git command did not stall: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		require.NoError(t, held.err)
		require.Positive(t, held.pid)
		child, err := os.FindProcess(held.pid)
		require.NoError(t, err)

		independentResult := make(chan error, 1)
		independentDone := make(chan struct{})
		go func() {
			defer close(independentDone)
			_, err := independent.PublishStage(ctx, manifest)
			independentResult <- err
		}()
		defer func() {
			// On the plain-runner mutant, release the inherited pipes before
			// cleanup joins the independent ingest and closes its head.
			_ = child.Kill()
			<-independentDone
		}()
		// The route's 10s Git deadline plus the runner's 1s pipe teardown
		// must finish without closing the test child's pipe ourselves.
		select {
		case err := <-result:
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, err, store_pebble.ErrStaleBase)
		case <-time.After(rebuildGitIgnoreBatchTimeout + 5*time.Second):
			t.Fatal("the stalled final Git command held ingest past its deadline")
		}
		require.Equal(t, "1", held.noLazy)
		select {
		case err := <-independentResult:
			require.NoError(t, err, "a different head can ingest after the refusal")
		case <-ctx.Done():
			t.Fatal("independent head never resumed ingest")
		}
		assertRefused(t, route, identity, store_pebble.ErrStaleBase)
		require.NoError(t, route.Stop())
		require.NoError(t, os.Remove(arm))
		reopened := open(t)
		// The missing executable makes a worker launch fail. Warm reuse
		// must return exactly the previously selected publication instead.
		require.NoError(t, StartRebuildRoute(ctx, reopened, root, cfg, logger, filepath.Join(fixture, "no-worker"), nil, leases))
		w, id := read(reopened)
		require.Equal(t, current, w)
		require.Equal(t, currentID, id)
	})

	gotBytes, err = os.ReadFile(currentSidecar)
	require.NoError(t, err)
	require.Equal(t, currentBytes, gotBytes)
	r = open(t)
	require.NoError(t, StartRebuildRoute(ctx, r, root, cfg, logger, exe, args, leases))
	afterFaults, afterFaultsID := read(r)
	require.Equal(t, current, afterFaults)
	require.Equal(t, currentID, afterFaultsID)
	assertNoLease()
}

// Exit nonzero only after receiving the final ACK for a real checked build.
func TestRebuildRouteLateExitChild(t *testing.T) {
	if os.Getenv("GORTEX_TEST_REBUILD_BUILD_CHILD") != "1" {
		t.Skip("worker entry point")
	}
	if err := RunRebuildBuildWorker(t.Context(), os.Args[len(os.Args)-1], os.Stdin, os.Stdout, zap.NewNop(), rebuildTestLinkOptions(t)); err != nil {
		os.Exit(1)
	}
	os.Exit(42)
}

func TestRebuildRouteRecipeUsesCurrentVersionsAndFrozenPolicy(t *testing.T) {
	idx := &Indexer{config: config.Default().Index}
	policy := rebuildParsePolicy{}
	before, err := idx.rebuildRouteRecipe(policy)
	require.NoError(t, err)

	lang := "typescript"
	version := extractorVersionForLang(lang)
	extractorVersions[lang] = version + 1
	t.Cleanup(func() { extractorVersions[lang] = version })
	after, err := idx.rebuildRouteRecipe(policy)
	require.NoError(t, err)
	require.NotEqual(t, before, after, "effective TypeScript extractor version must change the project seed")
	changed, err := idx.rebuildRouteRecipe(rebuildParsePolicy{TemporalEnvHelpers: []string{"example.env"}})
	require.NoError(t, err)
	require.NotEqual(t, after, changed, "frozen parse policy must change the project seed")

	idx.config.Workers++
	workers, err := idx.rebuildRouteRecipe(policy)
	require.NoError(t, err)
	require.Equal(t, after, workers, "worker count does not change output")
	idx.config.FallbackChunkers = []config.FallbackChunkerSpec{{Language: "custom", Extensions: []string{".fixture"}}}
	chunker, err := idx.rebuildRouteRecipe(policy)
	require.NoError(t, err)
	require.NotEqual(t, after, chunker, "output settings must change the project seed")
}

func TestRebuildRouteOfferOwnsAck(t *testing.T) {
	for _, accept := range []bool{false, true} {
		name := "refused"
		if accept {
			name = "accepted"
		}
		t.Run(name, func(t *testing.T) {
			lease := t.TempDir()
			w := store_pebble.Witness{Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile}
			req := rebuildBuildRequest{Witness: w, Incarnation: rebuildTestIncarnation}
			require.NoError(t, os.Mkdir(filepath.Join(lease, w.Stage.String()), 0o700))
			var in, acks bytes.Buffer
			require.NoError(t, writeRebuildBuildReply(&in, rebuildBuildReply{Witness: w}))
			stop := errors.New("end transport probe after manifest")
			err := receiveRebuildStageOffers(t.Context(), lease, req, &in, &acks,
				func(_ context.Context, tables store_pebble.StageTables, ack func() error) error {
					require.Equal(t, req.Incarnation, tables.Incarnation)
					require.Empty(t, acks.Bytes(), "no acknowledgement before admission")
					if !accept {
						return store_pebble.ErrStaleBase
					}
					require.NoError(t, ack())
					require.Equal(t, []byte{rebuildStageAck}, acks.Bytes(), "ACK is sent inside the accepted offer")
					return stop
				})
			if accept {
				require.ErrorIs(t, err, stop)
			} else {
				require.ErrorIs(t, err, store_pebble.ErrStaleBase)
				require.Empty(t, acks.Bytes())
			}
		})
	}
}

func TestRebuildRouteWindowsRefusesBeforeOwner(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("tests the Windows entry point")
	}
	// A missing root would fail identity observation if Start were reached.
	root := filepath.Join(t.TempDir(), "missing")
	route := &store_pebble.LiveRoute{}
	require.ErrorIs(t, StartRebuildRoute(t.Context(), route, root, config.IndexConfig{}, nil, "", nil, ""), errors.ErrUnsupported)
}
