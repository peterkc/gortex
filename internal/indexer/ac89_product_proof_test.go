package indexer

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_pebble/pebbletest"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

const (
	ac89H          = "9f1b29cdebbb70e5bbf9adf7afeee7fee5dcdfbd"
	ac89HTree      = "d1549618a185caf52a7624fc232959d7f19939b0"
	ac89Commit     = "ae2ff905c33dbbfb5f758f66bc1c4f571e662a77"
	ac89Tree       = "4e6c8de464b98894ead4b472182310f9044e12e5"
	ac89RSV        = 15 // H's declared resolver semantics version.
	ac89Selector   = "-test.run=^TestAC89ProductFullProof$"
	ac89SpillBytes = 1 << 20 // cmd/gortex's normal rebuild worker setting.
)

type ac89Manifest struct {
	Commit    string            `json:"commit"`
	Tree      string            `json:"tree"`
	HUT       string            `json:"hut"`
	Corpus    string            `json:"corpus"`
	Scope     string            `json:"scope"`
	FileCount int               `json:"file_count"`
	Files     map[string]string `json:"files"`
}

type ac89Publication struct {
	Witness  store_pebble.Witness                `json:"witness"`
	Identity store_pebble.LocalPublicationRecord `json:"identity"`
}

type ac89Worker struct {
	PID          int                     `json:"pid"`
	Profile      store_pebble.Profile    `json:"profile"`
	Recipe       store_pebble.HeadDigest `json:"bound_recipe"`
	BaseRecipe   store_pebble.HeadDigest `json:"base_recipe"`
	RSV          int                     `json:"rsv"`
	PeakRSSBytes uint64                  `json:"peak_rss_bytes"`
}

type ac89Arm struct {
	Root                string                     `json:"root"`
	OwnerPID            int                        `json:"owner_pid"`
	DeclaredProfile     store_pebble.Profile       `json:"declared_profile"`
	DeclaredBaseRecipe  store_pebble.HeadDigest    `json:"declared_base_recipe"`
	DeclaredRSV         int                        `json:"declared_rsv"`
	Worker              ac89Worker                 `json:"worker"`
	OwnerPeakRSSBytes   uint64                     `json:"owner_peak_rss_bytes"`
	StoreAllocatedBytes uint64                     `json:"store_allocated_bytes"`
	BuildElapsedNanos   int64                      `json:"build_elapsed_ns"`
	Publications        map[string]ac89Publication `json:"publications"`
	Reopened            ac89Publication            `json:"reopened"`
	Streams             map[string]ac89StreamStats `json:"streams"`
}

type ac89StageBinding struct {
	HUT            string `json:"hut"`
	HUTTree        string `json:"hut_tree"`
	Driver         string `json:"driver"`
	BinarySHA256   string `json:"binary_sha256"`
	Commit         string `json:"commit"`
	Tree           string `json:"tree"`
	ManifestSHA256 string `json:"manifest_sha256"`
	SetupSHA256    string `json:"setup_sha256"`
}

type ac89ArmSeal struct {
	Stage    string           `json:"stage"`
	Complete bool             `json:"complete"`
	Binding  ac89StageBinding `json:"binding"`
	Arm      ac89Arm          `json:"arm"`
}

func TestAC89ProductFullProof(t *testing.T) {
	root := os.Getenv("AC89_ROOT")
	if root == "" {
		t.Skip("AC89_ROOT not set: opt-in AC-89 Full corpus proof")
	}
	require.Equal(t, "linux", runtime.GOOS, "AC-89 corpus proof uses Linux RSS and allocated disk accounting")
	stage := os.Getenv("AC89_STAGE")
	out := os.Getenv("AC89_OUT")
	exe, err := os.Executable()
	require.NoError(t, err)
	binding := ac89CurrentBinding(t)
	manifest := ac89ReadManifest(t, root, out)
	require.NoError(t, ac89CheckPacketH(manifest, binding.Driver, func(args ...string) ([]byte, error) {
		// The wrapper runs the pinned binary in its verified driver checkout.
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"--no-replace-objects", "--no-optional-locks"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return cmd.Output()
	}))
	args := os.Args[1:]
	n := len(args)
	worker := n >= 3 && slices.Equal(args[n-3:n-1], []string{"--", "ac89-build"})
	owner := n >= 2 && slices.Equal(args[n-2:], []string{"--", "ac89-owner"})
	if worker || owner {
		arm := ac89ArmDir(out, stage)
		require.NotEmpty(t, arm, "AC-89 subprocess requires a build stage")
		armOut := filepath.Join(arm, "output")
		actual, err := filepath.EvalSymlinks(armOut)
		require.NoError(t, err)
		require.Equal(t, armOut, actual, "active arm directory must be canonical")
		_, err = os.Lstat(filepath.Join(arm, "seal.json"))
		require.ErrorIs(t, err, fs.ErrNotExist, "active arm must not already be sealed")
		if stage == "product-1" {
			_, err := ac89ReadArmSeal(out, "product", os.Getenv("AC89_PRODUCT_SEAL_SHA256"), binding)
			require.NoError(t, err)
		}
		if worker {
			lease := args[n-1]
			actual, err := filepath.EvalSymlinks(lease)
			require.NoError(t, err)
			require.Equal(t, lease, actual, "worker lease must be canonical")
			require.Equal(t, filepath.Join(armOut, "leases"), filepath.Dir(lease), "lease must belong to the active arm")
			ac89RunWorker(t.Context(), armOut, lease)
			return
		}
		ac89CheckSource(t, root, manifest)
		require.NoError(t, ac89CheckStageEntries(armOut))
		ac89RunArm(t, exe, root, armOut, manifest)
		return
	}

	require.Equal(t, binding.BinarySHA256, ac89FileSHA(t, exe), "AC-89 binary does not match the compiled pin")
	ac89CheckSource(t, root, manifest)
	require.NoError(t, ac89DispatchStage(t.Context(), out, binding, func(arm string) (ac89Arm, error) {
		return ac89LaunchOwner(t, exe, arm)
	}))
}

func ac89CheckPacketH(manifest ac89Manifest, driver string, git func(...string) ([]byte, error)) error {
	if manifest.HUT != ac89H {
		return fmt.Errorf("AC-89 manifest HUT differs: got %q, want %s", manifest.HUT, ac89H)
	}
	lineage, err := git("rev-list", "--parents", "-n1", "HEAD")
	if err != nil {
		return fmt.Errorf("read driver checkout lineage: %w", err)
	}
	if !slices.Equal(strings.Fields(string(lineage)), []string{driver, ac89H}) {
		return fmt.Errorf("AC-89 driver checkout HEAD or sole parent differs: got %q, want %s %s", strings.TrimSpace(string(lineage)), driver, ac89H)
	}
	tree, err := git("rev-parse", "--verify", "HEAD^1^{tree}")
	if err != nil {
		return fmt.Errorf("read driver parent tree: %w", err)
	}
	if strings.TrimSpace(string(tree)) != ac89HTree {
		return fmt.Errorf("AC-89 driver parent tree differs: got %q, want %s", strings.TrimSpace(string(tree)), ac89HTree)
	}
	return nil
}

func ac89SetupSHA(t *testing.T) string {
	t.Helper()
	setup := map[string]string{"go": runtime.Version(), "goos": runtime.GOOS, "goarch": runtime.GOARCH}
	for _, key := range []string{
		"AC89_SESSION_ID", "AC89_ROOT", "AC89_OUT", "AC89_MANIFEST", "AC89_PROFILE",
		"PATH", "LC_ALL", "GOMAXPROCS", "GOGC", "GOMEMLIMIT",
		"GORTEX_RESOLVE_FROM_RECONCILE", "GORTEX_SYNTH_EXTERNAL_CALLS",
	} {
		setup[key] = os.Getenv(key)
	}
	encoded, err := json.Marshal(setup)
	require.NoError(t, err)
	return ac89SHA(encoded)
}

func ac89CurrentBinding(t *testing.T) ac89StageBinding {
	t.Helper()
	require.NotEmpty(t, os.Getenv("AC89_SESSION_ID"), "AC89_SESSION_ID is required")
	driver, binary := os.Getenv("AC89_DRIVER_OID"), os.Getenv("AC89_BINARY_SHA256")
	require.Regexp(t, `^[0-9a-f]{40}$`, driver)
	require.Regexp(t, `^[0-9a-f]{64}$`, binary)
	return ac89StageBinding{
		HUT:            ac89H,
		HUTTree:        ac89HTree,
		Driver:         driver,
		BinarySHA256:   binary,
		Commit:         ac89Commit,
		Tree:           ac89Tree,
		ManifestSHA256: os.Getenv("AC89_MANIFEST_SHA256"),
		SetupSHA256:    ac89SetupSHA(t),
	}
}

func ac89SHA(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func ac89ArmDir(out, stage string) string {
	switch stage {
	case "product":
		return filepath.Join(out, "PRODUCT")
	case "product-1":
		return filepath.Join(out, "PRODUCT-1")
	default:
		return ""
	}
}

// Check the session layout before claiming new output. Existing directories
// record attempts, including failures, so none of the stages can be replayed.
func ac89CheckStageEntries(dir string, want ...string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			return fmt.Errorf("unexpected non-directory entry %q in %s", entry.Name(), dir)
		}
		names = append(names, entry.Name())
	}
	if !slices.Equal(want, names) {
		return fmt.Errorf("stale or unexpected session state in %s: want %v, got %v", dir, want, names)
	}
	return nil
}

func ac89DispatchStage(ctx context.Context, out string, binding ac89StageBinding, build func(string) (ac89Arm, error)) error {
	stage := os.Getenv("AC89_STAGE")
	var left ac89ArmSeal
	var err error
	switch stage {
	case "product":
		if err := ac89CheckStageEntries(out); err != nil {
			return err
		}
	case "product-1", "compare":
		left, err = ac89ReadArmSeal(out, "product", os.Getenv("AC89_PRODUCT_SEAL_SHA256"), binding)
		if err != nil {
			return err
		}
		if stage == "compare" {
			right, err := ac89ReadArmSeal(out, "product-1", os.Getenv("AC89_PRODUCT_1_SEAL_SHA256"), binding)
			if err != nil {
				return err
			}
			if err := ac89CheckStageEntries(out, "PRODUCT", "PRODUCT-1"); err != nil {
				return err
			}
			return ac89CompareArms(ctx, filepath.Join(out, "compare"), left, right)
		}
		if err := ac89CheckStageEntries(out, "PRODUCT"); err != nil {
			return err
		}
	default:
		return fmt.Errorf("AC89_STAGE must be product, product-1 or compare, got %q", stage)
	}

	arm := ac89ArmDir(out, stage)
	if err := os.Mkdir(arm, 0o700); err != nil {
		return err
	}
	result, err := build(arm)
	if err != nil {
		return err
	}
	pending := filepath.Join(arm, "seal.pending.json")
	if err := ac89WriteJSON(pending, ac89ArmSeal{stage, true, binding, result}); err != nil {
		return err
	}
	return os.Rename(pending, filepath.Join(arm, "seal.json"))
}

func ac89ReadArmSeal(out, stage, wantSHA string, binding ac89StageBinding) (ac89ArmSeal, error) {
	var seal ac89ArmSeal
	if wantSHA == "" {
		return seal, fmt.Errorf("%s saved seal SHA-256 is required", stage)
	}
	arm := ac89ArmDir(out, stage)
	path := filepath.Join(arm, "seal.json")
	actual, err := filepath.EvalSymlinks(path)
	if err != nil {
		return seal, fmt.Errorf("%s sealed arm receipt unavailable: %w", stage, err)
	}
	if actual != path {
		return seal, fmt.Errorf("%s sealed arm receipt path is not canonical", stage)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return seal, err
	}
	if ac89SHA(raw) != wantSHA {
		return seal, fmt.Errorf("%s seal SHA-256 differs from the saved value", stage)
	}
	if err := json.Unmarshal(raw, &seal); err != nil {
		return seal, err
	}
	if seal.Stage != stage || !seal.Complete || seal.Arm.Root != filepath.Join(arm, "output") {
		return seal, fmt.Errorf("%s seal does not identify a completed arm at the expected path", stage)
	}
	got := seal.Binding
	if got.HUT != binding.HUT || got.HUTTree != binding.HUTTree {
		return seal, fmt.Errorf("%s seal HUT or tree differs", stage)
	}
	if got.ManifestSHA256 != binding.ManifestSHA256 {
		return seal, fmt.Errorf("%s seal manifest SHA-256 differs", stage)
	}
	if got.SetupSHA256 != binding.SetupSHA256 {
		return seal, fmt.Errorf("%s seal setup SHA-256 differs", stage)
	}
	if got.Driver != binding.Driver || got.BinarySHA256 != binding.BinarySHA256 || got.Commit != binding.Commit || got.Tree != binding.Tree {
		return seal, fmt.Errorf("%s seal driver, binary or corpus pin differs", stage)
	}
	info, err := os.Lstat(seal.Arm.Root)
	if err != nil || !info.IsDir() {
		return seal, fmt.Errorf("%s sealed arm output directory unavailable", stage)
	}
	return seal, nil
}

func ac89LaunchOwner(t *testing.T, exe, arm string) (ac89Arm, error) {
	t.Helper()
	deadline, ok := t.Deadline()
	require.True(t, ok, "run with an explicit test timeout")
	timeout := time.Until(deadline) - 30*time.Second
	require.Positive(t, timeout, "AC-89 owner deadline exhausted")
	for _, dir := range []string{"home", "tmp", "cache", "state", "config", "output"} {
		require.NoError(t, os.Mkdir(filepath.Join(arm, dir), 0o700))
	}
	// A fresh owner process keeps the lifetime RSS specific to this arm.
	cmd := exec.CommandContext(t.Context(), exe, ac89Selector, "-test.timeout="+timeout.String(), "--", "ac89-owner")
	cmd.Env = append(os.Environ(), "HOME="+filepath.Join(arm, "home"), "TMPDIR="+filepath.Join(arm, "tmp"),
		"XDG_CACHE_HOME="+filepath.Join(arm, "cache"), "XDG_STATE_HOME="+filepath.Join(arm, "state"),
		"XDG_CONFIG_HOME="+filepath.Join(arm, "config"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return ac89Arm{}, fmt.Errorf("owner failed (retained at %s): %w", arm, err)
	}
	var built ac89Arm
	ac89ReadJSON(t, filepath.Join(arm, "output", "arm.json"), &built)
	return built, nil
}

func ac89CompareArms(ctx context.Context, out string, selected, cold ac89ArmSeal) error {
	if err := os.Mkdir(out, 0o700); err != nil {
		return err
	}
	left, right := selected.Arm, cold.Arm
	if left.Reopened.Identity.Incarnation == right.Reopened.Identity.Incarnation {
		return errors.New("AC-89 arms share a publication incarnation")
	}
	for _, stage := range store_pebble.CoreStages() {
		cut := ac89Cut(stage)
		leftPath := ac89StreamPath(left.Root, cut)
		rightPath := ac89StreamPath(right.Root, cut)
		diff, err := ac89Compare(ctx, leftPath, rightPath, [2]ac89StreamStats{left.Streams[cut], right.Streams[cut]})
		if diff != nil {
			err = errors.Join(err, ac89WriteJSON(filepath.Join(out, cut+"-diff.ndjson"), diff))
		}
		if err != nil {
			return fmt.Errorf("%s: %s vs %s: %w", cut, leftPath, rightPath, err)
		}
	}
	return ac89WriteJSON(filepath.Join(out, "receipt.json"), map[string]any{
		"status": "strict-byte-equal", "differences": 0, "binding": selected.Binding,
		"scope": "whole-pinned-checkout", "go_version": runtime.Version(),
		"product_seal_sha256":   os.Getenv("AC89_PRODUCT_SEAL_SHA256"),
		"product_1_seal_sha256": os.Getenv("AC89_PRODUCT_1_SEAL_SHA256"),
		"arms":                  [2]ac89Arm{left, right},
	})
}

func ac89ReadManifest(t *testing.T, root, out string) ac89Manifest {
	t.Helper()
	path := os.Getenv("AC89_MANIFEST")
	for _, p := range []string{root, out, path} {
		require.True(t, filepath.IsAbs(p) && filepath.Clean(p) == p, "AC-89 requires a clean absolute path: %q", p)
		actual, err := filepath.EvalSymlinks(p)
		require.NoError(t, err)
		require.Equal(t, actual, p, "AC-89 input and output paths must not alias through symlinks")
	}
	rel, err := filepath.Rel(root, out)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(rel, ".."+string(os.PathSeparator)), "AC89_OUT must be outside AC89_ROOT")
	require.Equal(t, ac89Commit, os.Getenv("AC89_COMMIT"))
	require.Equal(t, string(store_pebble.FullProfile), os.Getenv("AC89_PROFILE"))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, os.Getenv("AC89_MANIFEST_SHA256"), fmt.Sprintf("%x", sha256.Sum256(raw)), "AC-89 scoped manifest SHA-256 differs")
	var m ac89Manifest
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, ac89Commit, m.Commit)
	require.Equal(t, ac89Tree, m.Tree)
	require.Equal(t, "prime-agent", m.Corpus)
	require.Equal(t, "whole-pinned-checkout", m.Scope)
	require.Equal(t, 1267, m.FileCount)
	require.Len(t, m.Files, m.FileCount)
	return m
}

func ac89CheckSource(t *testing.T, root string, m ac89Manifest) {
	t.Helper()
	git := func(args ...string) []byte {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"--no-replace-objects", "--no-optional-locks", "-C", root}, args...)...)
		b, err := cmd.Output()
		require.NoError(t, err, "git %v", args)
		return b
	}
	require.Equal(t, root, strings.TrimSpace(string(git("rev-parse", "--show-toplevel"))))
	require.Equal(t, m.Commit+"\n"+m.Tree+"\n", string(git("rev-parse", "HEAD^{commit}", "HEAD^{tree}")))
	require.Empty(t, git("status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching"), "corpus checkout is not clean")
	paths := bytes.Split(bytes.TrimSuffix(git("ls-files", "--cached", "-z"), []byte{0}), []byte{0})
	require.Len(t, paths, len(m.Files))
	for _, key := range paths {
		p := string(key)
		require.True(t, fs.ValidPath(p) && p != ".", "invalid corpus path %q", p)
		want, ok := m.Files[p]
		require.True(t, ok, "undeclared tracked path %q", p)
		require.Equal(t, want, ac89FileSHA(t, filepath.Join(root, filepath.FromSlash(p))), "corpus bytes differ for %q", p)
	}
}

func ac89FileSHA(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open(name)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	h := sha256.New()
	_, err = io.Copy(h, f)
	require.NoError(t, err)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func ac89RunArm(t *testing.T, exe, root, out string, manifest ac89Manifest) {
	t.Helper()
	ctx := t.Context()
	cfg := config.Default().Index
	if _, ok := manifest.Files[".gortex.yaml"]; ok {
		loaded, err := config.Load(filepath.Join(root, ".gortex.yaml"))
		require.NoError(t, err)
		cfg = loaded.Index
	}
	reg, logger := parser.NewRegistry(), zap.NewNop()
	languages.RegisterAll(reg)
	languages.RegisterCustomGrammars(reg, cfg.Grammars, logger)
	languages.RegisterExtractorPlugins(reg, cfg.ExtractorPlugins, logger)
	languages.RegisterFallbackChunkers(reg, cfg.FallbackChunkers, logger)
	idx := New(graph.New(), reg, cfg, logger)
	defer idx.Close()
	require.NoError(t, idx.checkRebuildProvidersOff())
	src, err := source.NewFilesystemSource(root)
	require.NoError(t, err)
	defer func() { require.NoError(t, src.Close()) }()
	idx.SetRootPath(root)
	idx.SetContentSource(src)
	for _, dir := range []string{"parse", "leases"} {
		require.NoError(t, os.Mkdir(filepath.Join(out, dir), 0o700))
	}
	base := store_pebble.HeadDigest(sha256.Sum256([]byte("ac89-product:" + resolver.Version())))
	req := rebuildBuildRequest{
		Root:        root,
		ParseDir:    filepath.Join(out, "parse"),
		ParseLimit:  64 << 20,
		Incarnation: uuid.NewV7().String(),
		Policy:      freezeRebuildParsePolicy(root, cfg),
		Recipes:     make(map[string]rebuildDigest),
		Bounds:      rebuildTransformBounds{CaptureBytes: 1 << 20, FileBytes: 64 << 20},
		Witness:     store_pebble.Witness{Recipe: base, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	for _, lang := range reg.SupportedLanguages() {
		req.Recipes[lang] = rebuildDigest(sha256.Sum256([]byte("t180-h85-extractor:" + lang)))
	}
	arm := ac89Arm{
		Root:               out,
		OwnerPID:           os.Getpid(),
		DeclaredProfile:    req.Witness.Profile,
		DeclaredBaseRecipe: base,
		DeclaredRSV:        ac89RSV,
		Publications:       make(map[string]ac89Publication),
		Streams:            make(map[string]ac89StreamStats),
	}
	headDir := filepath.Join(out, "head")
	func() {
		h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		started := time.Now()
		err = idx.runRebuildCheckout(ctx, src, req, idx.excludeMatcher(), true, exe,
			[]string{ac89Selector, "--", "ac89-build"}, filepath.Join(out, "leases"), headDir,
			func(ctx context.Context, offer store_pebble.StageTables) error {
				digest, err := h.PublishStage(ctx, offer)
				if err != nil {
					return err
				}
				w, record, err := h.ReconcilePublication(nil)
				if err != nil {
					return err
				}
				if w.Stage != offer.Witness.Stage || record.WitnessDigest != digest || w.Profile != req.Witness.Profile {
					return fmt.Errorf("%s offered and published cut identities differ", w.Stage)
				}
				cut := ac89Cut(w.Stage)
				stream, err := ac89CaptureCut(ctx, h, out, cut, w, record)
				if err != nil {
					return fmt.Errorf("capture %s: %w", cut, err)
				}
				arm.Publications[cut] = ac89Publication{w, record}
				arm.Streams[cut] = stream
				return nil
			})
		arm.BuildElapsedNanos = time.Since(started).Nanoseconds()
		require.NoError(t, err, "AC-89 build and capture")
	}()
	var wantCuts []string
	for _, stage := range store_pebble.CoreStages() {
		wantCuts = append(wantCuts, ac89Cut(stage))
	}
	require.ElementsMatch(t, wantCuts, slices.Collect(maps.Keys(arm.Publications)), "published cuts")
	ac89ReadJSON(t, filepath.Join(out, "worker.json"), &arm.Worker)
	require.Equal(t, arm.DeclaredRSV, arm.Worker.RSV)
	require.Equal(t, arm.DeclaredBaseRecipe, arm.Worker.BaseRecipe)
	require.Equal(t, arm.DeclaredProfile, arm.Worker.Profile)
	for cut, p := range arm.Publications {
		require.Equal(t, arm.Worker.Recipe, p.Witness.Recipe, cut)
	}
	func() {
		h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		selected := arm.Publications["publication"]
		w, record, err := h.ReconcilePublication(&selected.Identity)
		require.NoError(t, err)
		arm.Reopened = ac89Publication{w, record}
		require.Equal(t, selected, arm.Reopened, "reopened publication identity")
	}()
	ac89CheckSource(t, root, manifest)
	// GNU du walks the closed, unshared head and reports allocated bytes.
	space, err := exec.CommandContext(ctx, "du", "--summarize", "--block-size=1", "--", headDir).Output()
	require.NoError(t, err)
	fields := strings.Fields(string(space))
	require.NotEmpty(t, fields)
	arm.StoreAllocatedBytes, err = strconv.ParseUint(fields[0], 10, 64)
	require.NoError(t, err)
	require.Positive(t, arm.StoreAllocatedBytes)
	arm.OwnerPeakRSSBytes = platform.ReadProcessMemory().PeakRSSBytes
	require.Positive(t, arm.OwnerPeakRSSBytes)
	require.Positive(t, arm.Worker.PeakRSSBytes)
	require.NoError(t, ac89WriteJSON(filepath.Join(out, "arm.json"), arm))
}

// The worker's stdout is the build protocol, not a Go test report.
func ac89RunWorker(ctx context.Context, out, lease string) {
	req, _, err := readRebuildBuildRequest(ctx, lease)
	if err == nil {
		err = RunRebuildBuildWorker(ctx, lease, os.Stdin, os.Stdout, zap.NewNop(),
			store_pebble.RebuildLinkOptions{SpillBytes: ac89SpillBytes})
	}
	if err == nil {
		err = ac89WriteJSON(filepath.Join(out, "worker.json"), ac89Worker{
			PID: os.Getpid(), Profile: req.Witness.Profile, Recipe: req.Witness.Recipe, BaseRecipe: req.BaseRecipe,
			RSV: resolver.ResolutionSemanticsVersion, PeakRSSBytes: platform.ReadProcessMemory().PeakRSSBytes,
		})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func ac89ReadJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, value), "%s", path)
}

func ac89WriteJSON(path string, value any) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return json.NewEncoder(file).Encode(value)
}

func ac89Cut(stage store_pebble.Stage) string {
	if stage == store_pebble.StageSearch {
		return "publication"
	}
	return "published-" + stage.String()
}

func ac89StreamPath(dir, cut string) string {
	return filepath.Join(dir, cut+"-physical.ndjson.gz")
}

type ac89Count struct {
	Keys  uint64 `json:"keys"`
	Bytes uint64 `json:"logical_bytes"`
}

type ac89StreamStats struct {
	Totals   ac89Count            `json:"totals"`
	Families map[string]ac89Count `json:"families"`
	SHA256   string               `json:"ndjson_sha256"`
}

func (s *ac89StreamStats) add(key, value []byte) {
	family := string(key[:1])
	n := uint64(len(key)) + uint64(len(value))
	row := s.Families[family]
	row.Keys++
	row.Bytes += n
	s.Families[family] = row
	s.Totals.Keys++
	s.Totals.Bytes += n
}

func ac89CaptureCut(ctx context.Context, h *store_pebble.Head, out, cut string, w store_pebble.Witness, record store_pebble.LocalPublicationRecord) (stats ac89StreamStats, err error) {
	checkpoint := filepath.Join(out, "capture-checkpoint")
	if err := h.Checkpoint(checkpoint); err != nil {
		return stats, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(checkpoint)) }()
	stats, seen, err := ac89Export(ctx, checkpoint, ac89StreamPath(out, cut))
	if err != nil {
		return stats, err
	}
	if seen["W"] != record.WitnessDigest || stats.Families["W"].Keys != 1 {
		return stats, errors.New("checkpoint W does not identify the published cut")
	}
	// W attests to all declared families except itself. H may declare a
	// zero-row manifest; absent rows for such a family must hash as empty.
	delete(seen, "W")
	for _, family := range w.Families {
		tag := string([]byte{family.Family})
		got := seen[tag]
		if stats.Families[tag].Keys == 0 {
			got = blake3.Sum256(nil)
		}
		if stats.Families[tag].Keys != family.Count || got != family.Digest {
			return stats, fmt.Errorf("family %s count or digest differs from publication witness", tag)
		}
		delete(seen, tag)
	}
	if len(seen) != 0 {
		return stats, fmt.Errorf("undeclared checkpoint families: %v", slices.Sorted(maps.Keys(seen)))
	}
	return stats, nil
}

// Stream a private checkpoint, not the live head.
func ac89Export(ctx context.Context, checkpoint, path string) (stats ac89StreamStats, families map[string]store_pebble.HeadDigest, err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return stats, nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	gz := gzip.NewWriter(file)
	defer func() { err = errors.Join(err, gz.Close()) }()
	wire := sha256.New()
	enc := json.NewEncoder(io.MultiWriter(gz, wire))
	stats.Families = make(map[string]ac89Count)
	digests := make(map[string]*blake3.Hasher)
	err = pebbletest.VisitRows(ctx, checkpoint, nil, nil, func(k, v []byte) error {
		if len(k) == 0 || k[0] >= 128 {
			return fmt.Errorf("invalid D127 key %x", k)
		}
		if err := enc.Encode([]any{hex.EncodeToString(k), v}); err != nil {
			return err
		}
		stats.add(k, v)
		family := string(k[:1])
		if digests[family] == nil {
			digests[family] = blake3.New()
		}
		if family == "W" {
			if len(k) != 1 {
				return fmt.Errorf("not a singleton witness key: %x", k)
			}
			_, _ = digests[family].Write(v)
			return nil
		}
		// Same framing as store_pebble.writeWitnessRow.
		var size [binary.MaxVarintLen64]byte
		for _, b := range [][]byte{k, v} {
			n := binary.PutUvarint(size[:], uint64(len(b)))
			_, _ = digests[family].Write(size[:n])
			_, _ = digests[family].Write(b)
		}
		return nil
	})
	if err != nil {
		return stats, nil, err
	}
	families = make(map[string]store_pebble.HeadDigest)
	for family, digest := range digests {
		families[family] = store_pebble.HeadDigest(digest.Sum(nil))
	}
	stats.SHA256 = fmt.Sprintf("%x", wire.Sum(nil))
	return stats, families, nil
}

type ac89Row struct {
	key, value []byte
	wire       []*string
}

type ac89Difference struct {
	Family string    `json:"family"`
	Key    string    `json:"key"`
	Left   []*string `json:"left"`
	Right  []*string `json:"right"`
}

type ac89Stream struct {
	reader   *bufio.Reader
	previous []byte
	wire     hash.Hash
	stats    ac89StreamStats
}

func (s *ac89Stream) next() (ac89Row, error) {
	line, err := s.reader.ReadBytes('\n')
	if err == io.EOF && len(line) == 0 {
		return ac89Row{}, io.EOF
	}
	if err != nil {
		return ac89Row{}, fmt.Errorf("truncated or unreadable D127 stream: %w", err)
	}
	var row ac89Row
	if err := json.Unmarshal(line, &row.wire); err != nil {
		return row, err
	}
	if len(row.wire) != 2 || row.wire[0] == nil {
		return row, errors.New("invalid D127 [key, value] record")
	}
	row.key, err = hex.DecodeString(*row.wire[0])
	if err != nil || len(row.key) == 0 || row.key[0] >= 128 || bytes.Compare(s.previous, row.key) >= 0 {
		return row, fmt.Errorf("invalid or out-of-order D127 key %q", *row.wire[0])
	}
	if row.wire[1] != nil {
		row.value, err = base64.StdEncoding.Strict().DecodeString(*row.wire[1])
		if err != nil {
			return row, err
		}
	}
	s.previous = row.key
	s.stats.add(row.key, row.value)
	_, _ = s.wire.Write(line)
	return row, nil
}

func ac89Compare(ctx context.Context, left, right string, want [2]ac89StreamStats) (_ *ac89Difference, err error) {
	// A shared omission would hide a family. Each census already matched
	// its own persisted witness; fail explicitly on a one-arm-only family.
	for i, arm := range want {
		for family := range arm.Families {
			if _, ok := want[1-i].Families[family]; !ok {
				return nil, fmt.Errorf("family only in one arm: %s", family)
			}
		}
	}
	var streams [2]ac89Stream
	for i, path := range [2]string{left, right} {
		f, openErr := os.Open(path)
		if openErr != nil {
			return nil, openErr
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		gz, openErr := gzip.NewReader(f)
		if openErr != nil {
			return nil, fmt.Errorf("open D127 gzip %s: %w", path, openErr)
		}
		defer func() { err = errors.Join(err, gz.Close()) }()
		streams[i] = ac89Stream{reader: bufio.NewReader(gz), wire: sha256.New(), stats: ac89StreamStats{Families: make(map[string]ac89Count)}}
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		l, le := streams[0].next()
		r, re := streams[1].next()
		if le != nil && le != io.EOF {
			return nil, fmt.Errorf("left D127 stream: %w", le)
		}
		if re != nil && re != io.EOF {
			return nil, fmt.Errorf("right D127 stream: %w", re)
		}
		if le == io.EOF && re == io.EOF {
			break
		}
		switch order := bytes.Compare(l.key, r.key); {
		case re == io.EOF || (le == nil && order < 0):
			return &ac89Difference{Family: string(l.key[:1]), Key: *l.wire[0], Left: l.wire}, fmt.Errorf("missing key %x in right stream", l.key)
		case le == io.EOF || order > 0:
			return &ac89Difference{Family: string(r.key[:1]), Key: *r.wire[0], Right: r.wire}, fmt.Errorf("extra key %x in right stream", r.key)
		case !bytes.Equal(l.value, r.value):
			return &ac89Difference{Family: string(l.key[:1]), Key: *l.wire[0], Left: l.wire, Right: r.wire}, fmt.Errorf("changed byte at key %x", l.key)
		}
	}
	// Both gzip readers reached verified EOF. Match the original export
	// census and hash too, so a cleanly re-encoded prefix cannot pass.
	for i, stream := range streams {
		stream.stats.SHA256 = fmt.Sprintf("%x", stream.wire.Sum(nil))
		if !reflect.DeepEqual(stream.stats, want[i]) {
			return nil, fmt.Errorf("stream %d differs from its complete export census or SHA-256", i)
		}
	}
	return nil, nil
}

func ac89TestPacketIdentity(t *testing.T) {
	t.Helper()
	// These are from the reviewed joined candidate, not the driver's constants.
	const hut = "9f1b29cdebbb70e5bbf9adf7afeee7fee5dcdfbd"
	const tree = "d1549618a185caf52a7624fc232959d7f19939b0"
	driver := strings.Repeat("1", 40)
	other := strings.Repeat("2", 40)
	for _, tc := range []struct {
		name    string
		hut     string
		lineage string
		tree    string
		want    string
	}{
		{"matches_packet", hut, driver + " " + hut, tree, ""},
		{"wrong_manifest_hut", other, driver + " " + hut, tree, "manifest HUT differs"},
		{"wrong_checkout_parent", hut, driver + " " + other, tree, "checkout HEAD or sole parent differs"},
		{"wrong_checkout_head", hut, other + " " + hut, tree, "checkout HEAD or sole parent differs"},
		{"multiple_checkout_parents", hut, driver + " " + hut + " " + other, tree, "checkout HEAD or sole parent differs"},
		{"wrong_checkout_parent_tree", hut, driver + " " + hut, other, "driver parent tree differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var manifest ac89Manifest
			require.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"hut":%q}`, tc.hut), &manifest))
			err := ac89CheckPacketH(manifest, driver, func(args ...string) ([]byte, error) {
				switch strings.Join(args, " ") {
				case "rev-list --parents -n1 HEAD":
					return []byte(tc.lineage + "\n"), nil
				case "rev-parse --verify HEAD^1^{tree}":
					return []byte(tc.tree + "\n"), nil
				default:
					return nil, fmt.Errorf("unexpected Git args: %q", args)
				}
			})
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAC89StageHandoff(t *testing.T) {
	t.Run("packet_identity", ac89TestPacketIdentity)
	// Set each input explicitly. The expected fields are independent of the
	// implementation's key list, so dropping any input changes the digest.
	setup := map[string]string{
		"go": runtime.Version(), "goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"AC89_SESSION_ID": "session", "AC89_ROOT": "/corpus", "AC89_OUT": "/stage",
		"AC89_MANIFEST": "/manifest", "AC89_PROFILE": "full", "PATH": "/tools/bin", "LC_ALL": "C",
		"GOMAXPROCS": "2", "GOGC": "100", "GOMEMLIMIT": "12GiB",
		"GORTEX_RESOLVE_FROM_RECONCILE": "1", "GORTEX_SYNTH_EXTERNAL_CALLS": "0",
	}
	for key, value := range setup {
		if !strings.HasPrefix(key, "go") {
			t.Setenv(key, value)
		}
	}
	t.Setenv("AC89_DRIVER_OID", strings.Repeat("1", 40))
	t.Setenv("AC89_BINARY_SHA256", strings.Repeat("2", 64))
	t.Setenv("AC89_MANIFEST_SHA256", strings.Repeat("3", 64))
	binding := ac89CurrentBinding(t)
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "valid"},
		{name: "missing_seal", want: "sealed arm receipt unavailable"},
		{name: "missing_saved_sha", want: "saved seal SHA-256 is required"},
		{name: "tampered_seal", want: "seal SHA-256 differs from the saved value"},
		{name: "wrong_hut", want: "seal HUT or tree differs"},
		{name: "wrong_manifest", want: "seal manifest SHA-256 differs"},
		{name: "wrong_setup", want: "seal setup SHA-256 differs"},
		{name: "wrong_stage", want: "seal does not identify a completed arm"},
		{name: "wrong_root", want: "seal does not identify a completed arm"},
		{name: "wrong_tree", want: "seal HUT or tree differs"},
		{name: "wrong_driver", want: "seal driver, binary or corpus pin differs"},
		{name: "wrong_binary", want: "seal driver, binary or corpus pin differs"},
		{name: "wrong_commit", want: "seal driver, binary or corpus pin differs"},
		{name: "wrong_corpus_tree", want: "seal driver, binary or corpus pin differs"},
		{name: "malformed", want: "invalid character"},
		{name: "missing_output", want: "sealed arm output directory unavailable"},
		{name: "output_is_file", want: "sealed arm output directory unavailable"},
		{name: "non_directory_entry", want: "unexpected non-directory entry"},
		{name: "used_product_root", want: "stale or unexpected session state"},
		{name: "incomplete", want: "seal does not identify a completed arm"},
		{name: "replayed_cold_arm", want: "stale or unexpected session state"},
		{name: "missing_stage", want: "AC89_STAGE must be"},
		{name: "unknown_stage", want: "AC89_STAGE must be"},
		{name: "compare_missing_cold_seal", want: "product-1 sealed arm receipt unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			// macOS temporary paths may contain a symlink; the driver wants a canonical root.
			out, err := filepath.EvalSymlinks(out)
			require.NoError(t, err)
			left := filepath.Join(out, "PRODUCT")
			leftOut := filepath.Join(left, "output")
			require.NoError(t, os.MkdirAll(leftOut, 0o700))
			sentinel := filepath.Join(leftOut, "arm.json")
			require.NoError(t, os.WriteFile(sentinel, []byte("selected arm evidence"), 0o600))
			seal := ac89ArmSeal{Stage: "product", Complete: true, Binding: binding, Arm: ac89Arm{Root: leftOut}}
			stage := "product-1"
			right := filepath.Join(out, "PRODUCT-1")
			switch tc.name {
			case "wrong_hut":
				seal.Binding.HUT = "other HUT"
			case "wrong_manifest":
				seal.Binding.ManifestSHA256 = "other manifest"
			case "wrong_setup":
				t.Setenv("PATH", "/different/bin")
			case "incomplete":
				seal.Complete = false
			case "wrong_stage":
				seal.Stage = "product-1"
			case "wrong_root":
				seal.Arm.Root = right
			case "wrong_tree":
				seal.Binding.HUTTree = "other HUT tree"
			case "wrong_driver":
				seal.Binding.Driver = "other driver"
			case "wrong_binary":
				seal.Binding.BinarySHA256 = "other binary"
			case "wrong_commit":
				seal.Binding.Commit = "other corpus commit"
			case "wrong_corpus_tree":
				seal.Binding.Tree = "other corpus tree"
			case "missing_output", "output_is_file":
				away := filepath.Join(left, "saved-output")
				require.NoError(t, os.Rename(leftOut, away))
				sentinel = filepath.Join(away, "arm.json")
				if tc.name == "output_is_file" {
					require.NoError(t, os.WriteFile(leftOut, []byte("file, not directory"), 0o600))
				}
			case "non_directory_entry":
				require.NoError(t, os.WriteFile(filepath.Join(out, "stray"), nil, 0o600))
			case "used_product_root":
				stage = "product"
			case "replayed_cold_arm":
				require.NoError(t, os.Mkdir(right, 0o700))
			case "missing_stage":
				stage = ""
			case "unknown_stage":
				stage = "other"
			case "compare_missing_cold_seal":
				stage = "compare"
				require.NoError(t, os.Mkdir(right, 0o700))
			}
			sealPath := filepath.Join(left, "seal.json")
			raw, err := json.Marshal(seal)
			require.NoError(t, err)
			if tc.name == "malformed" {
				raw = []byte("not JSON")
			}
			pin := ac89SHA(raw)
			if tc.name == "missing_saved_sha" {
				pin = ""
			}
			if tc.name == "tampered_seal" {
				// Change authenticated bytes without changing the decoded receipt.
				raw = append(raw, '\n')
			}
			if tc.name != "missing_seal" {
				require.NoError(t, os.WriteFile(sealPath, raw, 0o600))
			}
			t.Setenv("AC89_STAGE", stage)
			t.Setenv("AC89_PRODUCT_SEAL_SHA256", pin)
			t.Setenv("AC89_PRODUCT_1_SEAL_SHA256", pin)
			before, err := os.ReadDir(out)
			require.NoError(t, err)
			launches := 0
			err = ac89DispatchStage(t.Context(), out, ac89CurrentBinding(t), func(dir string) (ac89Arm, error) {
				launches++
				if tc.want != "" {
					return ac89Arm{}, errors.New("unexpected owner launch")
				}
				require.Equal(t, right, dir)
				armOut := filepath.Join(dir, "output")
				require.NoError(t, os.Mkdir(armOut, 0o700))
				return ac89Arm{Root: armOut}, nil
			})
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.Zero(t, launches)
				after, err := os.ReadDir(out)
				require.NoError(t, err)
				require.Equal(t, before, after, "refusal must leave the session root unchanged")
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, launches)
				var result ac89ArmSeal
				ac89ReadJSON(t, filepath.Join(right, "seal.json"), &result)
				require.Equal(t, ac89ArmSeal{Stage: "product-1", Complete: true, Binding: binding, Arm: ac89Arm{Root: filepath.Join(right, "output")}}, result)
				coldRaw, err := os.ReadFile(filepath.Join(right, "seal.json"))
				require.NoError(t, err)
				verified, err := ac89ReadArmSeal(out, "product-1", ac89SHA(coldRaw), binding)
				require.NoError(t, err)
				require.Equal(t, result, verified)
			}
			got, err := os.ReadFile(sentinel)
			require.NoError(t, err)
			require.Equal(t, "selected arm evidence", string(got))
			got, err = os.ReadFile(sealPath)
			if tc.name == "missing_seal" {
				require.ErrorIs(t, err, fs.ErrNotExist)
			} else {
				require.NoError(t, err)
				require.Equal(t, raw, got)
			}
		})
	}
	t.Run("compare", func(t *testing.T) { ac89TestCompareDispatch(t, binding) })
	t.Run("failed_owner_no_seal", func(t *testing.T) {
		t.Setenv("AC89_STAGE", "product")
		out := t.TempDir()
		fail := errors.New("owner stopped")
		err := ac89DispatchStage(t.Context(), out, binding, func(dir string) (ac89Arm, error) {
			return ac89Arm{}, fail
		})
		require.ErrorIs(t, err, fail)
		require.NoFileExists(t, filepath.Join(out, "PRODUCT", "seal.json"))
	})
	t.Run("setup_fields", func(t *testing.T) {
		raw, err := json.Marshal(setup)
		require.NoError(t, err)
		require.Equal(t, ac89SHA(raw), binding.SetupSHA256)
	})
}

func ac89TestCompareDispatch(t *testing.T, binding ac89StageBinding) {
	t.Helper()
	t.Setenv("AC89_STAGE", "compare")
	path, stats := ac89FixtureStream(t, map[string]string{"N1": "alpha", "W": "witness"})
	equal, err := os.ReadFile(path)
	require.NoError(t, err)
	path, _ = ac89FixtureStream(t, map[string]string{"N1": "alphA", "W": "witness"})
	changed, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "equal"},
		{name: "missing_left", want: "product sealed arm receipt unavailable"},
		{name: "missing_right", want: "product-1 sealed arm receipt unavailable"},
		{name: "tampered_left", want: "product seal SHA-256 differs"},
		{name: "tampered_right", want: "product-1 seal SHA-256 differs"},
		{name: "changed_stream", want: "changed byte at key"},
		{name: "used_compare_root", want: "stale or unexpected session state"},
		{name: "shared_incarnation", want: "arms share a publication incarnation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			for i, stage := range []string{"product", "product-1"} {
				armDir := ac89ArmDir(out, stage)
				armOut := filepath.Join(armDir, "output")
				require.NoError(t, os.MkdirAll(armOut, 0o700))
				arm := ac89Arm{Root: armOut, Streams: make(map[string]ac89StreamStats)}
				arm.Reopened.Identity.Incarnation = stage
				if tc.name == "shared_incarnation" {
					arm.Reopened.Identity.Incarnation = "same"
				}
				for _, cut := range store_pebble.CoreStages() {
					name := ac89Cut(cut)
					arm.Streams[name] = stats
					raw := equal
					if tc.name == "changed_stream" && i == 1 && cut == store_pebble.StageSearch {
						raw = changed
					}
					require.NoError(t, os.WriteFile(ac89StreamPath(armOut, name), raw, 0o600))
				}
				raw, err := json.Marshal(ac89ArmSeal{Stage: stage, Complete: true, Binding: binding, Arm: arm})
				require.NoError(t, err)
				t.Setenv([]string{"AC89_PRODUCT_SEAL_SHA256", "AC89_PRODUCT_1_SEAL_SHA256"}[i], ac89SHA(raw))
				side := []string{"left", "right"}[i]
				if tc.name == "tampered_"+side {
					raw = append(raw, '\n')
				}
				if tc.name != "missing_"+side {
					require.NoError(t, os.WriteFile(filepath.Join(armDir, "seal.json"), raw, 0o600))
				}
			}
			compare := filepath.Join(out, "compare")
			if tc.name == "used_compare_root" {
				require.NoError(t, os.Mkdir(compare, 0o700))
			}
			err = ac89DispatchStage(t.Context(), out, binding, func(string) (ac89Arm, error) {
				t.Fatal("compare must not launch an owner")
				return ac89Arm{}, nil
			})
			receipt := filepath.Join(compare, "receipt.json")
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				require.NoFileExists(t, receipt)
				if strings.HasPrefix(tc.name, "missing_") || strings.HasPrefix(tc.name, "tampered_") {
					require.NoDirExists(t, compare, "rejected seals cannot claim compare output")
				}
				return
			}
			require.NoError(t, err)
			var result struct{ Status string }
			ac89ReadJSON(t, receipt, &result)
			require.Equal(t, "strict-byte-equal", result.Status)
		})
	}
}

func TestAC89StreamCompare(t *testing.T) {
	left := map[string]string{"N1": "alpha", "N2": "beta", "W": "witness"}
	for _, tc := range []struct {
		name  string
		key   string
		value string
		want  string
	}{
		{name: "equal"},
		{name: "changed_byte", key: "N1", value: "alphA", want: "changed byte at key 4e31"},
		{name: "missing_key", key: "N2", want: "missing key 4e32"},
		{name: "extra_key", key: "N3", value: "gamma", want: "extra key 4e33"},
		{name: "truncated_stream", want: "truncated or unreadable D127 stream"},
		{name: "one_arm_family", key: "S1", value: "token", want: "family only in one arm: S"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			right := maps.Clone(left)
			if tc.key != "" {
				if tc.value == "" {
					delete(right, tc.key)
				} else {
					right[tc.key] = tc.value
				}
			}
			l, ls := ac89FixtureStream(t, left)
			r, rs := ac89FixtureStream(t, right)
			if tc.name == "truncated_stream" {
				info, err := os.Stat(r)
				require.NoError(t, err)
				require.NoError(t, os.Truncate(r, info.Size()-1)) // gzip trailer; all rows remain
			}
			diff, err := ac89Compare(t.Context(), l, r, [2]ac89StreamStats{ls, rs})
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.Nil(t, diff)
			require.Equal(t, ac89Count{Keys: 3, Bytes: 21}, ls.Totals)
			require.Equal(t, ls, rs)
		})
	}
}

func ac89FixtureStream(t *testing.T, rows map[string]string) (string, ac89StreamStats) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, pebbletest.WriteRows(dir, rows))
	path := ac89StreamPath(t.TempDir(), "publication")
	stats, _, err := ac89Export(t.Context(), dir, path)
	require.NoError(t, err)
	return path, stats
}
