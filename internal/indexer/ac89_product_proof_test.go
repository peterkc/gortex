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

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

const (
	ac89H          = "5bc08b911c3e047425817264603cab6949a170ad"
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

func TestAC89ProductFullProof(t *testing.T) {
	root := os.Getenv("AC89_ROOT")
	if root == "" {
		t.Skip("AC89_ROOT not set: opt-in AC-89 Full corpus proof")
	}
	out := os.Getenv("AC89_OUT")
	args := os.Args[1:]
	if n := len(args); n >= 3 && slices.Equal(args[n-3:n-1], []string{"--", "ac89-build"}) {
		ac89RunWorker(t.Context(), out, args[n-1])
		return
	}
	require.Equal(t, "linux", runtime.GOOS, "AC-89 corpus proof uses Linux RSS and allocated disk accounting")
	manifest := ac89ReadManifest(t, root, out)
	exe, err := os.Executable()
	require.NoError(t, err)
	deadline, ok := t.Deadline()
	require.True(t, ok, "run with an explicit test timeout")
	if n := len(args); n >= 2 && slices.Equal(args[n-2:], []string{"--", "ac89-owner"}) {
		ac89RunArm(t, exe, root, out, manifest)
		return
	}

	// Separate processes keep the lifetime RSS on each arm meaningful.
	var arms [2]ac89Arm
	for i, name := range []string{"PRODUCT", "PRODUCT-1"} {
		arm := filepath.Join(out, name)
		for _, dir := range []string{"home", "tmp", "cache", "state", "output"} {
			require.NoError(t, os.MkdirAll(filepath.Join(arm, dir), 0o700))
		}
		armOut := filepath.Join(arm, "output")
		timeout := time.Until(deadline) - 30*time.Second
		require.Positive(t, timeout, "AC-89 owner deadline exhausted before %s", name)
		cmd := exec.CommandContext(t.Context(), exe, ac89Selector, "-test.timeout="+timeout.String(), "--", "ac89-owner")
		cmd.Env = append(os.Environ(), "AC89_OUT="+armOut, "HOME="+filepath.Join(arm, "home"),
			"TMPDIR="+filepath.Join(arm, "tmp"), "XDG_CACHE_HOME="+filepath.Join(arm, "cache"),
			"XDG_STATE_HOME="+filepath.Join(arm, "state"), "XDG_CONFIG_HOME="+filepath.Join(arm, "config"))
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		require.NoError(t, cmd.Run(), "%s owner failed (retained at %s)", name, armOut)
		ac89ReadJSON(t, filepath.Join(armOut, "arm.json"), &arms[i])
	}
	require.NotEqual(t, arms[0].Reopened.Identity.Incarnation, arms[1].Reopened.Identity.Incarnation)
	for _, stage := range store_pebble.CoreStages() {
		cut := ac89Cut(stage)
		left, right := arms[0], arms[1]
		leftPath := ac89StreamPath(left.Root, cut)
		rightPath := ac89StreamPath(right.Root, cut)
		diff, err := ac89Compare(t.Context(), leftPath, rightPath, [2]ac89StreamStats{left.Streams[cut], right.Streams[cut]})
		if diff != nil {
			require.NoError(t, ac89WriteJSON(filepath.Join(out, cut+"-diff.ndjson"), diff))
		}
		require.NoError(t, err, "%s: %s vs %s", cut, leftPath, rightPath)
	}
	require.NoError(t, ac89WriteJSON(filepath.Join(out, "receipt.json"), map[string]any{
		"status": "strict-byte-equal", "differences": 0, "hut": ac89H, "commit": manifest.Commit, "tree": manifest.Tree,
		"scope": manifest.Scope, "manifest_sha256": os.Getenv("AC89_MANIFEST_SHA256"),
		"binary_sha256": ac89FileSHA(t, exe), "go_version": runtime.Version(),
		"arms": arms,
	}))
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
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Empty(t, entries, "AC89_OUT must be empty")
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
	require.Equal(t, ac89H, m.HUT)
	require.Equal(t, "whole-pinned-checkout", m.Scope)
	require.Equal(t, 1267, m.FileCount)
	require.Len(t, m.Files, m.FileCount)
	ac89CheckSource(t, root, m)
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
	require.Len(t, arm.Publications, len(store_pebble.CoreStages()))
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

// Stream a private checkpoint, using the same read-only test seam as
// pebbletest.ReadRows without its whole-range copy. Never open a live head here.
func ac89Export(ctx context.Context, checkpoint, path string) (stats ac89StreamStats, families map[string]store_pebble.HeadDigest, err error) {
	db, err := pebble.Open(checkpoint, &pebble.Options{ReadOnly: true})
	if err != nil {
		return stats, nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	it, err := db.NewIterWithContext(ctx, nil)
	if err != nil {
		return stats, nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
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
	for ok := it.First(); ok; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			return stats, nil, err
		}
		k := it.Key()
		if len(k) == 0 || k[0] >= 128 {
			return stats, nil, fmt.Errorf("invalid D127 key %x", k)
		}
		v, err := it.ValueAndErr()
		if err != nil {
			return stats, nil, err
		}
		if err := enc.Encode([]any{hex.EncodeToString(k), v}); err != nil {
			return stats, nil, err
		}
		stats.add(k, v)
		family := string(k[:1])
		if digests[family] == nil {
			digests[family] = blake3.New()
		}
		if family == "W" {
			if len(k) != 1 {
				return stats, nil, fmt.Errorf("not a singleton witness key: %x", k)
			}
			_, _ = digests[family].Write(v)
			continue
		}
		// Same framing as store_pebble.writeWitnessRow.
		var size [binary.MaxVarintLen64]byte
		for _, b := range [][]byte{k, v} {
			n := binary.PutUvarint(size[:], uint64(len(b)))
			_, _ = digests[family].Write(size[:n])
			_, _ = digests[family].Write(b)
		}
	}
	if err := errors.Join(ctx.Err(), it.Error()); err != nil {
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
	db, err := pebble.Open(dir, &pebble.Options{})
	require.NoError(t, err)
	func() {
		defer func() { require.NoError(t, db.Close()) }()
		for k, v := range rows {
			require.NoError(t, db.Set([]byte(k), []byte(v), pebble.Sync))
		}
	}()
	path := ac89StreamPath(t.TempDir(), "publication")
	stats, _, err := ac89Export(t.Context(), dir, path)
	require.NoError(t, err)
	return path, stats
}
