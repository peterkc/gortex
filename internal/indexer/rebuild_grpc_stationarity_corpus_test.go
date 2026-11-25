package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// Pinned T175 native receipt (Gortex P0, config SHA in the receipt is
// over a recursively sorted JSON object, not Go's struct declaration order).
const t180ExpectedIndexConfig = `{"AffectedByReresolveMax":0,"Content":{"IndexData":false,"MaxDataBytes":67108864,"MaxDocumentBytes":10485760,"MaxImageBytes":0},"Coverage":{"Clones":{"Enabled":null,"Threshold":0},"Codegen":{"Enabled":null,"Languages":null},"Concurrency":{"Enabled":null,"Languages":null},"Configs":{"Enabled":null,"Languages":null},"Constants":{"Enabled":null,"Languages":null},"CrossLanguage":{"Enabled":null,"Languages":null},"Fixtures":{"Enabled":null,"Languages":null},"Flags":{"Enabled":null,"Recognizers":null},"FunctionShape":{"Enabled":null,"Languages":null},"Licenses":{"Enabled":null,"Languages":null},"Modules":{"Enabled":null,"Languages":null},"Observability":{"Enabled":null,"Languages":null},"Ownership":{"Enabled":null,"Languages":null},"Pubsub":{"Enabled":null,"Languages":null},"SQL":{"Dialect":"","Enabled":null,"Migrations":{"Format":"","Paths":null},"ORM":{"Detect":null},"StringLiterals":{"Enabled":null,"MinConfidence":""}},"Todos":{"Enabled":null,"MaxText":0,"Tags":null},"TypeShape":{"Enabled":null,"Languages":null}},"CrashIsolation":false,"EventBus":null,"Exclude":["vendor/**","node_modules/**","**/*_test.go","dist/**","*.pb.go",".venv","venv","env",".pyenv",".git",".claude/worktrees/**","results/**"],"ExtractorPlugins":null,"FallbackChunkers":null,"Grammars":null,"HTTPClientAliases":null,"Include":null,"IndexGeneratedParsers":false,"IndexMinified":false,"IndexProse":true,"Languages":["go","typescript","python","rust","java"],"MaxExtractMillis":0,"MaxFileSize":0,"MaxParseBytesInFlight":536870912,"Merkle":false,"ScopedGlobalPasses":null,"SkipEmbed":null,"SkipSearch":null,"SkipUntrackedAssets":false,"SynthesizeExternalCalls":null,"SynthesizeSpeculativeDispatch":null,"Transforms":null,"Workers":8}`
const t180ExpectedIndexConfigSHA = "5ca9b31599d9fd6c57eda2e93fc1ed69dff4a827392ee90049018bb8397b4a7a"

func t180CheckIndexConfig(t *testing.T, raw []byte) string {
	t.Helper()
	var want, got map[string]any
	require.NoError(t, json.Unmarshal([]byte(t180ExpectedIndexConfig), &want))
	require.NoError(t, json.Unmarshal(raw, &got))
	canonical, err := json.Marshal(got)
	require.NoError(t, err)
	// Compare the complete typed JSON object before hashing; the diff names
	// changed fields and includes both full public P0 config bodies.
	require.Equal(t, want, got, "T175 expected JSON: %s\nActual JSON: %s", t180ExpectedIndexConfig, canonical)
	digest := fmt.Sprintf("%x", sha256.Sum256(canonical))
	require.Equal(t, t180ExpectedIndexConfigSHA, digest)
	return digest
}

func TestT180IndexConfigPin(t *testing.T) {
	var cfg config.IndexConfig
	require.NoError(t, json.Unmarshal([]byte(t180ExpectedIndexConfig), &cfg))
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.Equal(t, "88b1dd7310aa380f38a57ce6584121b577630ec9d690f316f6d35ec2c5d4c3f9", fmt.Sprintf("%x", sha256.Sum256(raw)), "struct order differs from sorted map order")
	require.Equal(t, t180ExpectedIndexConfigSHA, t180CheckIndexConfig(t, raw))
	var changed map[string]any
	require.NoError(t, json.Unmarshal(raw, &changed))
	changed["Workers"] = float64(1)
	mutated, err := json.Marshal(changed)
	require.NoError(t, err)
	require.NotEqual(t, t180ExpectedIndexConfigSHA, fmt.Sprintf("%x", sha256.Sum256(mutated)), "changed option must not match the pin")
}

func TestRebuildT180GRPCStationarityCorpus(t *testing.T) {
	corpus := os.Getenv("T180_CORPUS")
	if corpus == "" {
		t.Skip("requires the private D18 corpus inputs")
	}
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	var commit, manifestSum, configSum string
	var exported int
	switch corpus {
	case "gortex":
		commit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
		manifestSum = "e804ea95cb4ff842fe1c382cdfb8d8eb6271ca8ddf98c385d87f977a847d4af6"
		configSum = "29cda5fd2b6fb92edde9f5755efa0d757e1ca0fabe1d71c6f874214b74f23484"
		exported = 8117
	default:
		t.Fatalf("unknown corpus %q", corpus)
	}
	root, manifest, out := os.Getenv("T180_CHECKOUT"), os.Getenv("T180_MANIFEST"), os.Getenv("T180_CENSUS_OUT")
	for _, p := range []string{root, manifest, out} {
		require.True(t, filepath.IsAbs(p) && filepath.Clean(p) == p, "invalid owned path %q", p)
	}
	raw, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.Equal(t, manifestSum, fmt.Sprintf("%x", sha256.Sum256(raw)))
	var pin struct {
		Commit    string            `json:"commit"`
		FileCount int               `json:"file_count"`
		Files     map[string]string `json:"files"`
	}
	require.NoError(t, json.Unmarshal(raw, &pin))
	require.Equal(t, commit, pin.Commit)
	require.Equal(t, exported, pin.FileCount)
	require.Len(t, pin.Files, exported)
	require.NoError(t, checkRebuildCorpusTree(root, pin.Files))

	cfg := config.Default().Index
	if configSum != "" {
		path := filepath.Join(root, ".gortex.yaml")
		cfgBytes, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, configSum, fmt.Sprintf("%x", sha256.Sum256(cfgBytes)))
		loaded, err := config.Load(path)
		require.NoError(t, err)
		cfg = loaded.Index
	}
	reg := parser.NewRegistry()
	logger := zap.NewNop()
	languages.RegisterAll(reg)
	languages.RegisterCustomGrammars(reg, cfg.Grammars, logger)
	languages.RegisterExtractorPlugins(reg, cfg.ExtractorPlugins, logger)
	languages.RegisterFallbackChunkers(reg, cfg.FallbackChunkers, logger)
	idx := New(graph.New(), reg, cfg, logger)
	t.Cleanup(idx.Close)
	require.NoError(t, idx.checkRebuildProvidersOff())
	src, err := source.NewFilesystemSource(root)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, src.Close()) })
	require.NoError(t, checkRebuildGitWorktreeRoot(src.FrozenRoot()))
	idx.SetRootPath(root)
	idx.SetContentSource(src)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 64 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: make(map[string]rebuildDigest),
		Bounds:  rebuildTransformBounds{CaptureBytes: 1 << 20, FileBytes: 64 << 20},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest(sha256.Sum256([]byte("t180-h85-diagnostic"))), Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	for _, lang := range reg.SupportedLanguages() {
		req.Recipes[lang] = rebuildDigest(sha256.Sum256([]byte("t180-h85-extractor:" + lang)))
	}
	req.Config, err = json.Marshal(cfg)
	require.NoError(t, err)
	indexConfigSHA := t180CheckIndexConfig(t, req.Config)
	var stages []store_pebble.Stage
	var observations []t180GRPCSample
	var counts rebuildParsedCounts
	var pathSHA string
	stop := errors.New("T180 private tail observed")
	rebuildT180GRPCProbe = func(stage string, build *store_pebble.BuildStore, parsed rebuildParsedCounts, receipts iter.Seq2[store_pebble.ParseFacts, error]) error {
		counts = parsed
		if stage == "file_graph" {
			h := sha256.New()
			for _, path := range slices.Sorted(maps.Keys(parsed.census.byPath)) {
				fmt.Fprintf(h, "%d:%s", len(path), path)
			}
			pathSHA = fmt.Sprintf("%x", h.Sum(nil))
			if parsed.census.admitted != 3258 || pathSHA != "24791690e8dc98946bd2ec869247d8caf3712d723308434c9bd8346135a00dc4" {
				return fmt.Errorf("native admission differs: %d %s", parsed.census.admitted, pathSHA)
			}
			raw := t180GRPCSample{Stage: "raw_receipts"}
			var seen uint64
			for facts, err := range receipts {
				if err != nil {
					return err
				}
				seen++
				for _, n := range facts.Nodes {
					raw.node(n)
				}
				for _, e := range facts.Edges {
					raw.edge(e)
				}
			}
			if seen != parsed.census.admitted {
				return fmt.Errorf("incomplete raw receipt stream: %d", seen)
			}
			checkErr := raw.check()
			if checkErr == nil && (raw.Calls != 211482 || raw.Interfaces != 533) {
				checkErr = fmt.Errorf("T180 raw domain counts differ from native: %d/%d", raw.Calls, raw.Interfaces)
				raw.Mismatch = checkErr.Error()
			}
			observations = append(observations, raw)
			if checkErr != nil {
				return checkErr
			}
		}
		sample := t180GRPCSample{Stage: stage}
		view := build.RebuildView()
		if err := view.VisitNodes(t.Context(), func(n *graph.Node) error { sample.node(n); return nil }); err != nil {
			return err
		}
		if err := view.VisitEdges(t.Context(), func(e *graph.Edge) error { sample.edge(e); return nil }); err != nil {
			return err
		}
		checkErr := sample.check()
		observations = append(observations, sample)
		if checkErr != nil {
			return checkErr
		}
		if stage == "private_tail" {
			return stop
		}
		return nil
	}
	defer func() { rebuildT180GRPCProbe = nil }()
	gate := idx.newContentAdmissionGate()
	var boundReq rebuildBuildRequest
	err = withRebuildCheckoutBuildInputs(t.Context(), t.TempDir(), src, req, idx.excludeMatcher(), true,
		func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
			return idx.freezeRebuildCheckoutLeaf(t.Context(), src.FrozenRoot(), key, mode, member, gate, int64(req.Bounds.FileBytes), raw, emit)
		}, func(epoch rebuildCheckoutInputs, raw *int64, emit func(rebuildSidecarRow) error) (string, error) {
			return captureRebuildCheckoutFacts(t.Context(), src, epoch, true, cfg.Coverage.IsEnabled("modules"), raw, emit)
		}, func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
			boundReq = bound
			if err := writeRebuildBuildRequest(t.Context(), lease, bound, cfg, inputs); err != nil {
				return err
			}
			return buildRebuildStages(t.Context(), lease, logger, store_pebble.OpenBuild, rebuildTestLinkOptions(t), func(offer store_pebble.StageTables) error {
				stages = append(stages, offer.Witness.Stage)
				return nil // private tables only; no serving head, ingest or ACK
			})
		})
	status, failure := "incomplete", ""
	if errors.Is(err, stop) && len(observations) == 4 && counts.census != nil &&
		len(stages) == 2 && stages[0] == store_pebble.StageManifest && stages[1] == store_pebble.StageFileGraph {
		status = "complete"
	} else if err != nil {
		failure = err.Error()
	} else {
		failure = "missing private cuts"
	}
	var languages map[string]uint64
	if counts.census != nil {
		languages = counts.census.byID
	}
	b, outErr := json.MarshalIndent(map[string]any{
		"status": status, "error": failure, "corpus": corpus, "commit": commit,
		"manifest_sha256": manifestSum, "config_sha256": configSum, "config": cfg,
		"index_config_sha256": indexConfigSHA, "index_config_struct_sha256": fmt.Sprintf("%x", sha256.Sum256(req.Config)),
		"native_trace_sha256":      "6ebb4eeb70cfbe74b4c0dc1f8f8d984c3bdd69fc1274b2e6c9632ec5b0958dcc",
		"native_typed_rows_sha256": "80fd69fb3cedfbf23bda6573f1e2a87c342ca187c738d726547ca14b35acd5d8",
		"b2_input_root":            fmt.Sprintf("%x", boundReq.Witness.Input), "frozen_inputs": fmt.Sprintf("%x", boundReq.Witness.FrozenInputs),
		"providers_off": boundReq.ProvidersOff, "path_set_sha256": pathSHA,
		"admitted": counts.parsed + counts.reused, "languages": languages, "stages": stages, "samples": observations,
	}, "", "  ")
	require.NoError(t, outErr)
	f, outErr := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, outErr)
	_, outErr = f.Write(b)
	require.NoError(t, errors.Join(outErr, f.Close()))
	require.Equal(t, "complete", status, "T180 refused: %s", failure)
}

// Full typed Go rows from the verified T175 native first-turn trace. A match
// does not certify any other writer domain or authorize a stage offer.
type t180GRPCRow struct {
	graph.Edge
	Confidence float64        `json:"confidence"`
	Meta       map[string]any `json:"meta"`
}

type t180GRPCSample struct {
	Stage            string        `json:"stage"`
	Calls            uint64        `json:"calls"`
	Interfaces       uint64        `json:"interfaces"`
	Registrations    uint64        `json:"server_registrations"`
	ServerInterfaces uint64        `json:"server_interfaces"`
	TypedStubs       uint64        `json:"typed_stubs"`
	Rows             []t180GRPCRow `json:"rows"`
	Mismatch         string        `json:"mismatch,omitempty"`
}

func (s *t180GRPCSample) node(n *graph.Node) {
	if n == nil || n.Kind != graph.KindInterface {
		return
	}
	s.Interfaces++
	if n.Name == "ServerServer" {
		s.ServerInterfaces++
	}
}

func (s *t180GRPCSample) edge(e *graph.Edge) {
	if e == nil || e.Kind != graph.EdgeCalls {
		return
	}
	s.Calls++
	if service, _ := e.Meta["grpc_register_service"].(string); service == "Server" {
		s.Registrations++
	}
	via, _ := e.Meta["via"].(string)
	service, _ := e.Meta["grpc_service"].(string)
	method, _ := e.Meta["grpc_method"].(string)
	if via != "grpc.stub" || service == "" || method == "" {
		return
	}
	s.TypedStubs++
	if s.TypedStubs > 2 {
		return
	}
	// For this two-row scope every metadata value must be a string. Keep
	// the entire row; do not allow JSON coercion to establish typed equality.
	for _, key := range []string{e.From, e.To, e.FilePath, e.Origin, e.ConfidenceLabel, e.Tier, e.Context, e.ReturnUsage, e.Via, e.Alias} {
		if len(key) > 4096 {
			s.Mismatch = "oversized typed stub field"
			return
		}
	}
	if len(e.Meta) != 4 {
		s.Mismatch = "unexpected typed stub metadata"
		return
	}
	for k, v := range e.Meta {
		text, ok := v.(string)
		if !ok || len(k) > 4096 || len(text) > 4096 {
			s.Mismatch = "invalid typed stub metadata"
			return
		}
	}
	row := *e
	row.Meta = maps.Clone(e.Meta)
	s.Rows = append(s.Rows, t180GRPCRow{Edge: row, Confidence: e.Confidence, Meta: row.Meta})
}

func t180ExpectedRows() []t180GRPCRow {
	rows := make([]t180GRPCRow, 0, 2)
	for _, item := range []struct {
		method, usage string
		line          int
	}{{"Error", "returned", 151}, {"FetchHealth", "assigned", 155}} {
		e := graph.Edge{From: "cmd/gortex/proxy_cmd.go::probeRemote", To: "unresolved::grpc::Server::" + item.method,
			Kind: graph.EdgeCalls, FilePath: "cmd/gortex/proxy_cmd.go", Line: item.line,
			Meta: map[string]any{"via": "grpc.stub", "grpc_service": "Server", "grpc_method": item.method, "return_usage": item.usage}}
		rows = append(rows, t180GRPCRow{Edge: e, Meta: e.Meta})
	}
	return rows
}

func (s *t180GRPCSample) check() error {
	slices.SortFunc(s.Rows, func(a, b t180GRPCRow) int { return strings.Compare(a.To, b.To) })
	if s.Mismatch != "" || s.Registrations != 0 || s.ServerInterfaces != 0 || s.TypedStubs != 2 || !reflect.DeepEqual(s.Rows, t180ExpectedRows()) {
		if s.Mismatch == "" {
			s.Mismatch = "typed stub or supplier domain differs from native"
		}
		return fmt.Errorf("T180 %s: %s", s.Stage, s.Mismatch)
	}
	return nil
}

func TestRebuildT180GRPCStationarityRejectsChangedDomain(t *testing.T) {
	for _, change := range []string{"none", "missing", "extra", "bound", "confidence", "meta", "registration", "interface"} {
		t.Run(change, func(t *testing.T) {
			s := t180GRPCSample{Stage: "fixture"}
			rows := t180ExpectedRows()
			switch change {
			case "missing":
				rows = rows[:1]
			case "extra":
				rows = append(rows, rows[0])
			case "bound":
				rows[0].To = "handler.go::Error"
			case "confidence":
				rows[0].Edge.Confidence = 0.5
			case "meta":
				rows[0].Edge.Meta["grpc_method"] = 1
			case "registration":
				s.edge(&graph.Edge{Kind: graph.EdgeCalls, Meta: map[string]any{"grpc_register_service": "Server"}})
			case "interface":
				s.node(&graph.Node{Kind: graph.KindInterface, Name: "ServerServer"})
			}
			for _, row := range rows {
				s.edge(&row.Edge)
			}
			if change == "none" {
				require.NoError(t, s.check())
			} else {
				require.Error(t, s.check())
			}
		})
	}
}

func checkRebuildCorpusTree(root string, files map[string]string) error {
	dirs := map[string]bool{".": true}
	for rel := range files {
		if !fs.ValidPath(rel) || rel == "." {
			return fmt.Errorf("invalid P0 path %q", rel)
		}
		for d := filepath.Dir(rel); !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	seen := 0
	err := filepath.WalkDir(root, func(p string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == ".git" && item.IsDir() {
			return filepath.SkipDir // VM wrapper independently checks HEAD and the entire index.
		}
		if item.IsDir() && dirs[rel] {
			return nil
		}
		want, ok := files[rel]
		if !ok || !item.Type().IsRegular() {
			return fmt.Errorf("undeclared or non-regular physical entry %q", rel)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(b)) != want {
			return fmt.Errorf("P0 bytes differ for %q", rel)
		}
		seen++
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(files) {
		return fmt.Errorf("P0 file count: seen %d, want %d", seen, len(files))
	}
	return nil
}
