package store_pebble

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

func contractBatches(batches ...RebuildContractBatch) iter.Seq2[RebuildContractBatch, error] {
	return func(yield func(RebuildContractBatch, error) bool) {
		for _, batch := range batches {
			if !yield(batch, nil) {
				return
			}
		}
	}
}

func testContractRow() *graph.Node {
	return &graph.Node{ID: "http::GET::/a", Kind: graph.KindContract, Name: "http::GET::/a", Language: "contract", FilePath: "old.go",
		Meta: map[string]any{"type": "http", "role": "provider", "contract_owner_record": true, "contract_meta": map[string]any{
			"status_codes": []int{200, 404}, "empty": []int{}, "nil": []int(nil), "absent": nil,
			"owner": map[string]string{"name": "a"},
		}}}
}

func testContractOmission() RebuildContractOmission {
	return RebuildContractOmission{RepoPrefix: "old", FilePath: "old.go", Type: contracts.ContractHTTP, ID: "http::GET::/deferred", RecordKey: HeadDigest{1}}
}

func TestContractsStagePublishesExactDiff(t *testing.T) {
	for _, profile := range []Profile{DefaultProfile, FullProfile} {
		t.Run(string(profile), func(t *testing.T) {
			ctx := t.Context()
			worker, head, files, declared, raw, _, _ := relationsStageFixture(t, profile)
			// Change the FileGraph node's secondary keys during Relations, so
			// the retained predecessor has both new rows and tombstones.
			owner := *declared
			owner.Kind, owner.Name = graph.KindFunction, "Handler"
			worker.AddNode(&owner)
			shapeNode := &graph.Node{ID: "old.go::T", Kind: graph.KindType, Name: "T", FilePath: "old.go", RepoPrefix: "old", Language: "go", Meta: map[string]any{"ordinary": true}}
			var deep any = "leaf"
			for range metaMaxNativeDepth + 4 {
				deep = []any{deep}
			}
			shapeNode.Meta["extension"] = deep // Forces a format-1 JSON leaf past the native depth.
			shapeNode.Meta["legacy_shape"] = &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: "X", Type: "int"}}}
			local := &graph.Node{ID: "old.go::local", Kind: graph.KindLocal, Name: "local", FilePath: "old.go", RepoPrefix: "old"}
			seed := &graph.Node{ID: "dep::example.org/pkg", Kind: graph.KindContract, Name: "dep::example.org/pkg", FilePath: "go.mod", Language: "contract",
				Meta: map[string]any{"type": "dependency", "role": "consumer"}}
			parseContract := &graph.Node{ID: "route::goframe::GET::/a", Kind: graph.KindContract, Name: "GET /a", Language: "go", FilePath: "old.go"}
			imp := &graph.Edge{From: owner.ID, To: seed.ID, Kind: graph.EdgeImports, FilePath: owner.FilePath, Line: 1}
			worker.AddBatch([]*graph.Node{shapeNode, local, seed, parseContract}, []*graph.Edge{imp})
			goReturn := &graph.Edge{From: owner.ID, To: "external::error", Kind: graph.EdgeReturns, FilePath: owner.FilePath, Line: 2, Origin: graph.OriginASTInferred}
			worker.AddEdge(goReturn)
			require.NoError(t, worker.recordExternalReceipt(ParseFacts{EffectiveLanguage: "go", File: graph.FileMetaRow{FilePath: owner.FilePath}}, goReturn))
			relations, err := worker.PrepareRelations(ctx, t.TempDir(), files, nil)
			require.NoError(t, err)
			base, err := worker.RetainRelations(ctx, files, relations)
			require.NoError(t, err)
			relationDigest, err := head.PublishStage(ctx, relations)
			require.NoError(t, err)
			pinned := stageRead(t, head)
			oldRows := relationsSavedRows(t, pinned)
			oldShapeNode, err := point(pinned, pendingNodeKey(shapeNode.ID), copyValue)
			require.NoError(t, err)
			beforeBytes := pinned.RepoMemoryEstimate("old").NodeBytes
			shape := &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: "Z", Type: "int", Required: true}, {Name: "A", Type: "[]string", Repeated: true}}, Notes: []string{}}
			contract := testContractRow()
			completedSeed := *seed
			completedSeed.Meta = map[string]any{"type": "dependency", "role": "consumer", "contract_meta": map[string]any{"version": "v1.2.3"}}
			provided := &graph.Edge{From: owner.ID, To: contract.ID, Kind: graph.EdgeProvides, FilePath: owner.FilePath, Line: 3, Meta: map[string]any{"contract_meta": map[string]any{"status_codes": []int{200, 404}}}}
			route := &graph.Edge{From: owner.ID, To: contract.ID, Kind: graph.EdgeHandlesRoute, FilePath: owner.FilePath, Line: 3}
			omitted := &graph.Edge{From: local.ID, To: contract.ID, Kind: graph.EdgeConsumes, FilePath: owner.FilePath, Line: 4}
			omission := testContractOmission()
			decodeCuts := make(map[string]ContractsSealCut)
			ctx = WithContractsSealObserver(ctx, func(c ContractsSealCut) {
				if c.Decode != nil {
					decodeCuts[c.Name] = c
				}
			})
			tables, err := worker.PrepareContracts(ctx, t.TempDir(), base, contractBatches(
				RebuildContractBatch{Edges: []*graph.Edge{provided, route, omitted}, Omitted: []RebuildContractOmission{omission}},
				RebuildContractBatch{Nodes: []*graph.Node{contract, &completedSeed}, Shapes: map[string]*contracts.Shape{shapeNode.ID: shape}},
			), ContractCoverage{OmittedRecords: 1})
			require.NoError(t, err)
			require.Contains(t, decodeCuts, "decode-overlap-batch-node")
			require.Contains(t, decodeCuts, "decode-overlap-endpoint-edge")
			require.Contains(t, decodeCuts, "decode-overlap-endpoint-node")
			require.Contains(t, decodeCuts, "decode-overlap-collect-node")
			require.Contains(t, decodeCuts, "decode-overlap-collect-edge")
			require.Contains(t, decodeCuts, "decode-overlap-shape-owner")
			require.Contains(t, decodeCuts, "decode-overlap-gold-node")
			require.Contains(t, decodeCuts, "decode-overlap-gold-edge")
			require.Contains(t, decodeCuts, "decode-overlap-gold-shape")
			require.Contains(t, decodeCuts, "decode-overlap-diff-edge")
			for _, name := range []string{"decode-overlap-endpoint-node", "decode-overlap-gold-node"} {
				cut := decodeCuts[name]
				require.Positive(t, cut.Decode.ChargedBytes)
				require.GreaterOrEqual(t, cut.UsedBytes, cut.Decode.ChargedBytes)
			}
			require.Equal(t, uint64(2), decodeCuts["decode-overlap-endpoint-node"].Decode.Scopes)
			ownerCut := decodeCuts["decode-overlap-shape-owner"].Decode
			require.Equal(t, uint64(2), ownerCut.JSONLeaves)
			require.Equal(t, uint64(1), ownerCut.DecoderBorrowerBound)
			require.NotContains(t, decodeCuts, "exit", "no decoded scopes remain on exit")
			require.Equal(t, relationDigest, tables.Base)
			require.Equal(t, StageContracts, tables.Witness.Stage)
			var ids []string
			require.NoError(t, worker.VisitPreparedContractIDs(ctx, tables, func(id string) error { ids = append(ids, id); return nil }))
			require.Equal(t, []string{seed.ID, contract.ID}, ids)
			bad := tables
			bad.Base = HeadDigest{99}
			_, err = head.PublishStage(ctx, bad)
			require.ErrorIs(t, err, ErrStaleBase)
			bad = tables
			bad.Incarnation = testReplacementIncarnation
			_, err = head.PublishStage(ctx, bad)
			require.ErrorIs(t, err, ErrStaleBase)
			_, err = head.PublishStage(ctx, tables)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, tables)
			require.ErrorIs(t, err, ErrStageOrder)
			current := stageRead(t, head)
			key, err := contractOmissionKey(omission)
			require.NoError(t, err)
			value, err := point(current, key, copyValue)
			require.NoError(t, err)
			record, err := decodeContractOmission(key, value)
			require.NoError(t, err)
			require.Equal(t, omission, record)
			oldValue, err := point(pinned, key, copyValue)
			require.NoError(t, err)
			require.Nil(t, oldValue)
			require.Equal(t, contract, current.GetNode(contract.ID))
			require.Equal(t, &completedSeed, current.GetNode(seed.ID))
			require.Equal(t, []*graph.Edge{imp}, current.GetInEdges(seed.ID))
			require.Equal(t, 1, current.count("external import endpoints"))
			require.Contains(t, current.GetOutEdges(owner.ID), raw)
			require.Contains(t, current.GetInEdges(contract.ID), provided)
			require.Contains(t, current.GetInEdges(contract.ID), route)
			require.Equal(t, []*graph.Node{contract}, current.FindNodesByName(contract.Name))
			if profile == FullProfile {
				require.Contains(t, current.GetInEdges(contract.ID), omitted)
				require.Equal(t, 3, current.count("in total", contract.ID))
			} else {
				require.NotContains(t, current.GetInEdges(contract.ID), omitted)
				require.Equal(t, 2, current.count("in total", contract.ID))
			}
			savedShape, err := point(current, contractShapeKey(shapeNode.ID), decodeContractShape)
			require.NoError(t, err)
			require.Equal(t, shape, savedShape)
			newShapeNode, err := point(current, pendingNodeKey(shapeNode.ID), copyValue)
			require.NoError(t, err)
			require.Equal(t, oldShapeNode, newShapeNode)
			shapeBytes, err := encodeContractShape(shape)
			require.NoError(t, err)
			require.Equal(t, beforeBytes+uint64(len(shapeBytes)), current.RepoMemoryEstimate("old").NodeBytes)
			require.Equal(t, pinned.NodeCount()+1, current.NodeCount())
			require.Equal(t, tables.Witness.Families, relationsSavedWitness(t, current))
			require.NoError(t, current.ReadError())
			require.Equal(t, oldRows, relationsSavedRows(t, pinned))
			require.Nil(t, pinned.GetNode(contract.ID))
			require.Equal(t, seed, pinned.GetNode(seed.ID))
			require.ErrorAs(t, pinned.RequireStage(StageContracts), new(*ErrStagePending))
			oldShape, err := point(pinned, contractShapeKey(shapeNode.ID), decodeContractShape)
			require.NoError(t, err)
			require.Nil(t, oldShape)
		})
	}
}

func TestContractsStageRefusals(t *testing.T) {
	for _, mode := range []string{"duplicate node", "duplicate edge", "duplicate shape", "duplicate omission", "missing omission", "uncounted omission", "collision", "missing endpoint", "unproved matches", "missing shape type", "stale predecessor", "corrupt predecessor", "unclaimed node change", "unclaimed edge change", "empty", "only deferred"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			worker, head, files, declared, _, _, _ := relationsStageFixture(t, FullProfile)
			owner := *declared
			owner.Kind = graph.KindType
			worker.AddNode(&owner)
			peer := owner
			peer.ID += "Peer"
			if mode == "unproved matches" {
				worker.AddNode(&peer)
			}
			relations, err := worker.PrepareRelations(ctx, t.TempDir(), files, nil)
			require.NoError(t, err)
			if mode == "stale predecessor" {
				relations.Base = HeadDigest{9}
				_, err := worker.RetainRelations(ctx, files, relations)
				require.ErrorIs(t, err, ErrStaleBase)
				return
			}
			base, err := worker.RetainRelations(ctx, files, relations)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, relations)
			require.NoError(t, err)
			pinned := stageRead(t, head)
			oldRows := relationsSavedRows(t, pinned)
			contract := testContractRow()
			e := &graph.Edge{From: owner.ID, To: contract.ID, Kind: graph.EdgeProvides, FilePath: owner.FilePath}
			batch := RebuildContractBatch{Nodes: []*graph.Node{contract}, Edges: []*graph.Edge{e}}
			shape := &contracts.Shape{Kind: "struct"}
			var again RebuildContractBatch
			var coverage ContractCoverage
			switch mode {
			case "duplicate node":
				again.Nodes = []*graph.Node{contract}
			case "duplicate edge":
				again.Edges = []*graph.Edge{e}
			case "duplicate shape":
				batch.Shapes = map[string]*contracts.Shape{owner.ID: shape}
				again.Shapes = batch.Shapes
			case "duplicate omission":
				batch.Omitted = []RebuildContractOmission{testContractOmission()}
				again.Omitted = batch.Omitted
				coverage.OmittedRecords = 2
			case "missing omission":
				coverage.OmittedRecords = 1
			case "uncounted omission":
				batch.Omitted = []RebuildContractOmission{testContractOmission()}
			case "collision":
				contract.ID = owner.ID
			case "missing endpoint":
				e.To = "external::unproved"
			case "unproved matches":
				// Both endpoints exist. The offer must still refuse a
				// late edge with no pre-restore contract record proof.
				require.NotNil(t, pinned.GetNode(peer.ID), "fixture must supply a second sealed symbol")
				batch.Edges = []*graph.Edge{{From: owner.ID, To: peer.ID,
					Kind: graph.EdgeMatches, FilePath: owner.FilePath, Line: 2,
					Origin: graph.OriginASTResolved, Confidence: 1, ConfidenceLabel: "EXTRACTED"}}
			case "missing shape type":
				batch.Shapes = map[string]*contracts.Shape{"absent": shape}
			case "unclaimed node change":
				worker.AddNode(&graph.Node{ID: owner.ID, Name: "changed", Kind: graph.KindType})
			case "unclaimed edge change":
				worker.AddEdge(&graph.Edge{From: owner.ID, To: owner.ID, Kind: graph.EdgeImports})
			case "corrupt predecessor":
				require.NotEmpty(t, base.paths)
				require.NoError(t, os.Remove(base.paths[0]))
			case "empty", "only deferred":
				batch = RebuildContractBatch{}
				if mode == "only deferred" {
					a := testContractOmission()
					b := a
					b.RecordKey = HeadDigest{2}
					batch.Omitted = []RebuildContractOmission{a, b}
					coverage.OmittedRecords = 2
				}
			}
			stage, err := worker.PrepareContracts(ctx, t.TempDir(), base, contractBatches(batch, again), coverage)
			if mode == "empty" || mode == "only deferred" {
				require.NoError(t, err)
				if mode == "empty" {
					require.Empty(t, stage.Files)
				} else {
					require.NotEmpty(t, stage.Files)
				}
				require.Equal(t, &coverage, stage.Witness.Contracts)
				_, err = head.PublishStage(ctx, stage)
				require.NoError(t, err)
				current := stageRead(t, head)
				require.NoError(t, current.RequireStage(StageContracts))
				require.Equal(t, pinned.NodeCount(), current.NodeCount())
				require.Equal(t, stage.Witness.Families, relationsSavedWitness(t, current))
				return
			}
			require.ErrorIs(t, err, ErrContractsSeal)
			if mode == "unproved matches" {
				require.ErrorContains(t, err, "missing selected endpoint proof")
			}
			if mode == "collision" {
				var collision *ContractIDCollisionError
				require.ErrorAs(t, err, &collision)
				require.Equal(t, owner.ID, collision.ID)
				require.Equal(t, 1, collision.Count)
			}
			require.Empty(t, stage)
			require.Equal(t, oldRows, relationsSavedRows(t, stageRead(t, head)))
			require.ErrorAs(t, stageRead(t, head).RequireStage(StageContracts), new(*ErrStagePending))
		})
	}
}

func TestContractShapeCodec(t *testing.T) {
	for _, fields := range [][]contracts.ShapeField{nil, {}, {{Name: "A", Type: "int", Comment: "wire", JSONTag: "a", Required: true, Repeated: true}}} {
		shape := &contracts.Shape{Kind: "struct", Fields: fields, Notes: []string{"note"}}
		raw, err := encodeContractShape(shape)
		require.NoError(t, err)
		got, err := decodeContractShape(raw)
		require.NoError(t, err)
		require.Equal(t, shape, got)
		for n := range len(raw) {
			_, err := decodeContractShape(raw[:n])
			require.Error(t, err)
		}
		_, err = decodeContractShape(append(bytes.Clone(raw), 0))
		require.Error(t, err)
	}
	require.NotEqual(t, contractShapeKey("a\x00b"), contractShapeKey("a"))
}

func TestContractOmissionCodec(t *testing.T) {
	o := testContractOmission()
	for _, id := range []string{"", "http::GET::/a\x00b"} {
		o.ID = id
		key, err := contractOmissionKey(o)
		require.NoError(t, err)
		value := []byte{contractOmissionFormat}
		got, err := decodeContractOmission(key, value)
		require.NoError(t, err)
		require.Equal(t, o, got)
		for n := range len(key) {
			_, err := decodeContractOmission(key[:n], value)
			require.ErrorIs(t, err, errInvalidRecord)
		}
		_, err = decodeContractOmission(key, []byte{0})
		require.ErrorIs(t, err, errInvalidRecord)
	}
	o.FilePath = strings.Repeat("a", maxContractOmissionKeyBytes)
	_, err := contractOmissionKey(o)
	require.ErrorIs(t, err, errInvalidRecord)
}

func TestContractsStageOmissionScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*RebuildContractOmission)
		want   string
	}{
		{"unadmitted file", func(o *RebuildContractOmission) { o.FilePath = "not-admitted.py" }, "omission lacks admitted file scope"},
		{"foreign repo", func(o *RebuildContractOmission) { o.RepoPrefix = "other" }, "omission lacks admitted file scope"},
		{"empty scope", func(o *RebuildContractOmission) { o.FilePath = "" }, "omission scope"},
		{"unknown type", func(o *RebuildContractOmission) {
			o.Type = "invented"
			o.ID = ""
		}, "omission type or ID"},
		{"mismatched ID", func(o *RebuildContractOmission) { o.ID = "env::KNOWN" }, "omission type or ID"},
		{"OpenAPI alias", func(o *RebuildContractOmission) { o.Type = contracts.ContractOpenAPI }, ""},
		{"dependency alias", func(o *RebuildContractOmission) {
			o.Type = contracts.ContractDependency
			o.ID = "dep::example.org/pkg"
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			worker, head, files, _, _, _, _ := relationsStageFixture(t, FullProfile)
			relations, err := worker.PrepareRelations(ctx, t.TempDir(), files, nil)
			require.NoError(t, err)
			base, err := worker.RetainRelations(ctx, files, relations)
			require.NoError(t, err)
			_, err = head.PublishStage(ctx, relations)
			require.NoError(t, err)
			omitted := testContractOmission()
			tc.change(&omitted)
			batch := RebuildContractBatch{Omitted: []RebuildContractOmission{omitted}}
			stage, err := worker.PrepareContracts(ctx, t.TempDir(), base, contractBatches(batch), ContractCoverage{OmittedRecords: 1})
			if tc.want == "" {
				require.NoError(t, err)
				require.Equal(t, uint64(1), stage.Witness.Contracts.OmittedRecords)
				return
			}
			require.ErrorIs(t, err, ErrContractsSeal)
			require.ErrorContains(t, err, tc.want)
			require.Zero(t, stage)
			require.ErrorAs(t, stageRead(t, head).RequireStage(StageContracts), new(*ErrStagePending))
		})
	}
}

func TestContractOmissionNativeIDTypes(t *testing.T) {
	held := RebuildSpringConfigHeldOutOmission("repo", "Reader.java")
	require.True(t, contractOmissionIDMatchesType(held))
	forged := held
	forged.RecordKey = HeadDigest{1}
	require.False(t, contractOmissionIDMatchesType(forged))
	forged.RecordKey = RebuildSpringConfigUnknownOmission("repo", "application.yml").RecordKey
	require.False(t, contractOmissionIDMatchesType(forged))
	require.NotEqual(t, held.RecordKey, RebuildSpringConfigUnknownOmission("repo", "Reader.java").RecordKey)
	unknown := RebuildSpringConfigUnknownOmission("repo", "application.yml")
	require.True(t, contractOmissionIDMatchesType(unknown))
	forged = unknown
	forged.RecordKey = held.RecordKey
	require.False(t, contractOmissionIDMatchesType(forged))
	unknown.FilePath = "different.yml"
	require.False(t, contractOmissionIDMatchesType(unknown))
	for _, record := range []RebuildContractOmission{
		{Type: contracts.ContractHTTP, ID: "http::GET::/users"},
		{Type: contracts.ContractGRPC, ID: "grpc::UserService::GetUser"},
		{Type: contracts.ContractThrift, ID: "thrift::Calculator::ping"},
		{Type: contracts.ContractGraphQL, ID: "graphql::Query::user"},
		{Type: contracts.ContractTopic, ID: "topic::kafka::orders"},
		{Type: contracts.ContractWS, ID: "ws::message"},
		{Type: contracts.ContractEnv, ID: "env::DATABASE_URL"},
		{Type: contracts.ContractOpenAPI, ID: "http::GET::/pets"},
		{Type: contracts.ContractDependency, ID: "dep::example.org/pkg"},
		{Type: contracts.ContractDI, ID: "di::Notifier"},
		{Type: contracts.ContractTRPC, ID: "trpc::userRouter.getUser"},
		{Type: contracts.ContractType(graph.EdgeReadsConfig), ID: "cfg::spring::w::r::server.port"},
	} {
		require.True(t, contractOmissionIDMatchesType(record), "%s: %s", record.Type, record.ID)
	}
	for _, id := range []string{"http", "http::"} {
		require.False(t, contractOmissionIDMatchesType(RebuildContractOmission{Type: contracts.ContractHTTP, ID: id}))
	}
	for _, id := range []string{"", "cfg::spring::", "env::MISSING"} {
		require.False(t, contractOmissionIDMatchesType(RebuildContractOmission{Type: contracts.ContractType(graph.EdgeReadsConfig), ID: id}))
	}
}

func TestContractStageRejectsInvalidBatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		batch RebuildContractBatch
		want  string
	}{
		{"invalid node", RebuildContractBatch{Nodes: []*graph.Node{{ID: "ordinary", Kind: graph.KindType}}}, "invalid contract stage node"},
		{"nil node", RebuildContractBatch{Nodes: []*graph.Node{nil}}, "invalid contract stage node"},
		{"empty node ID", RebuildContractBatch{Nodes: []*graph.Node{{Kind: graph.KindConfigKey}}}, "invalid contract stage node"},
		{"proxy node", RebuildContractBatch{Nodes: []*graph.Node{{ID: "cfg::local", Kind: graph.KindConfigKey, Stub: true, Origin: "peer"}}}, "invalid contract stage node"},
		{"proxy ID", RebuildContractBatch{Nodes: []*graph.Node{{ID: graph.ProxyNodeID("peer", "cfg::key"), Kind: graph.KindConfigKey}}}, "invalid contract stage node"},
		{"builtin ID", RebuildContractBatch{Nodes: []*graph.Node{{ID: "builtin::len", Kind: graph.KindConfigKey}}}, "invalid contract stage node"},
		{"unresolved ID", RebuildContractBatch{Nodes: []*graph.Node{{ID: "unresolved::key", Kind: graph.KindConfigKey}}}, "invalid contract stage node"},
		{"external import ID", RebuildContractBatch{Nodes: []*graph.Node{{ID: "external::lib", Kind: graph.KindConfigKey}}}, "invalid contract stage node"},
		{"wrong registry language", RebuildContractBatch{Nodes: []*graph.Node{{ID: "http::GET::/a", Kind: graph.KindContract, Language: "go"}}}, "contract registry node language"},
		{"unsplit shape", RebuildContractBatch{Nodes: []*graph.Node{{ID: "env::A", Kind: graph.KindContract, Language: "contract", Meta: map[string]any{"shape": nil}}}}, "contract batch must supply split shape rows"},
		{"invalid edge", RebuildContractBatch{Edges: []*graph.Edge{{From: "", To: "env::A", Kind: graph.EdgeProvides}}}, "invalid contract stage edge"},
		{"nil edge", RebuildContractBatch{Edges: []*graph.Edge{nil}}, "invalid contract stage edge"},
		{"empty edge target", RebuildContractBatch{Edges: []*graph.Edge{{From: "a", Kind: graph.EdgeProvides}}}, "invalid contract stage edge"},
		{"invalid structural target", RebuildContractBatch{Edges: []*graph.Edge{{From: "a", To: "a.go::F#param:x", Kind: graph.EdgeImplements}}}, "invalid contract stage edge"},
		{"unproved Call", RebuildContractBatch{Edges: []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeCalls}}}, "unproved contract Call emitter"},
		{"unexpected edge kind", RebuildContractBatch{Edges: []*graph.Edge{{From: "a", To: "b", Kind: graph.EdgeReferences}}}, "unexpected contract stage edge kind"},
		{"empty type ID", RebuildContractBatch{Shapes: map[string]*contracts.Shape{"": {Kind: "struct"}}}, "empty contract shape ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			err := b.writeContractBatch(t.Context(), nil, tc.batch, nil)
			require.ErrorIs(t, err, errInvalidRecord)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestContractStageAttemptAndIDVisit(t *testing.T) {
	ctx := t.Context()
	b, _, files, _, _, _, _ := relationsStageFixture(t, FullProfile)
	relations, err := b.PrepareRelations(ctx, t.TempDir(), files, nil)
	require.NoError(t, err)
	base, err := b.RetainRelations(ctx, files, relations)
	require.NoError(t, err)
	unsealed := relations
	unsealed.Witness.Stage = StageContracts
	unsealed.Witness.Contracts = &ContractCoverage{}
	visit := func(string) error {
		t.Fatal("unsealed ID visit reached its callback")
		return nil
	}
	require.ErrorContains(t, b.VisitPreparedContractIDs(ctx, unsealed, visit), "does not name the prepared stage")
	prepared, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(), ContractCoverage{})
	require.NoError(t, err)
	require.NoError(t, b.VisitPreparedContractIDs(ctx, prepared, visit)) // built-empty
	stale := prepared
	stale.Witness.Recipe[0] ^= 1
	require.ErrorContains(t, b.VisitPreparedContractIDs(ctx, stale, visit), "does not name the prepared stage")
	require.ErrorContains(t, b.VisitPreparedContractIDs(ctx, prepared, nil), "does not name the prepared stage")
	stage, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(), ContractCoverage{})
	require.ErrorContains(t, err, "contracts already attempted for this build")
	require.Zero(t, stage)
}

func TestContractsStageRejectsUnclaimedPrimaryChanges(t *testing.T) {
	for _, kind := range []string{"node", "edge"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			b, _, files, owner, _, _, _ := relationsStageFixture(t, FullProfile)
			relations, err := b.PrepareRelations(ctx, t.TempDir(), files, nil)
			require.NoError(t, err)
			base, err := b.RetainRelations(ctx, files, relations)
			require.NoError(t, err)
			if kind == "node" {
				changed := *owner
				changed.Meta = map[string]any{"late": true}
				b.AddNode(&changed)
			} else {
				b.AddEdge(&graph.Edge{From: owner.ID, To: owner.ID, Kind: graph.EdgeProvides, FilePath: owner.FilePath, Line: 9})
			}
			stage, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(), ContractCoverage{})
			require.ErrorIs(t, err, ErrContractsSeal)
			require.ErrorContains(t, err, "unclaimed primary row changed after relations")
			require.Zero(t, stage)
		})
	}
}

func TestContractsStageRetainsIncumbentEdge(t *testing.T) {
	ctx := t.Context()
	worker, head, files, source, _, _, _ := relationsStageFixture(t, FullProfile)
	incumbent := &graph.Edge{From: source.ID, To: source.ID, Kind: graph.EdgeProvides, FilePath: source.FilePath, Line: 9,
		Origin: graph.OriginASTInferred, Meta: map[string]any{"owner": "first"}}
	worker.AddEdge(incumbent)
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), files, nil)
	require.NoError(t, err)
	base, err := worker.RetainRelations(ctx, files, relations)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	pinned := stageRead(t, head)
	loser := *incumbent
	loser.Origin = "later"
	loser.Meta = map[string]any{"owner": "second"}
	inserted := *incumbent
	inserted.Line++
	seenIncumbentDecode := false
	ctx = WithContractsSealObserver(ctx, func(c ContractsSealCut) {
		if c.Name == "decode-overlap-batch-edge" && c.Decode != nil {
			seenIncumbentDecode = c.Decode.ChargedBytes > 0
		}
	})
	stage, err := worker.PrepareContracts(ctx, t.TempDir(), base, contractBatches(RebuildContractBatch{
		Edges: []*graph.Edge{&loser, &inserted},
	}), ContractCoverage{})
	require.NoError(t, err)
	require.True(t, seenIncumbentDecode, "incumbent lookup must use a charged decode")
	require.NotEmpty(t, stage.Files)
	for edge, want := range map[*graph.Edge]bool{incumbent: false, &inserted: true} {
		marked, err := pendingGet(worker.pending, contractBatchKey('e', pendingEdgeKey(edge)), func([]byte) (bool, error) { return true, nil })
		require.NoError(t, err)
		require.Equal(t, want, marked)
	}
	_, err = head.PublishStage(ctx, stage)
	require.NoError(t, err)
	current := stageRead(t, head)
	require.Contains(t, current.GetOutEdges(source.ID), incumbent)
	require.ElementsMatch(t, append(pinned.GetOutEdges(source.ID), &inserted), current.GetOutEdges(source.ID))
	require.Equal(t, pinned.EdgeIdentityRevisions(), current.EdgeIdentityRevisions())
}

func TestRetainRelationsRefusesWrongWitness(t *testing.T) {
	ctx := t.Context()
	b, _, files, _, _, _, _ := relationsStageFixture(t, FullProfile)
	relations, err := b.PrepareRelations(ctx, t.TempDir(), files, nil)
	require.NoError(t, err)
	other := newBuild(t, FullProfile)
	_, err = other.RetainRelations(ctx, files, relations)
	require.ErrorContains(t, err, "needs retained relations from this build")
	wrong := relations
	wrong.Witness.Stage = StageFileGraph
	_, err = b.RetainRelations(ctx, files, wrong)
	require.ErrorContains(t, err, "needs retained relations from this build")
	wrong = relations
	wrong.Witness.Profile = DefaultProfile
	_, err = b.RetainRelations(ctx, files, wrong)
	require.ErrorContains(t, err, "needs retained relations from this build")
	wrong = relations
	wrong.Dir = "relative"
	_, err = b.RetainRelations(ctx, files, wrong)
	require.ErrorContains(t, err, "needs retained relations from this build")
	for _, tag := range []byte{familyManifest, familyFileMeta} {
		wrong = relations
		wrong.Witness.Families = slices.Clone(relations.Witness.Families)
		for i := range wrong.Witness.Families {
			if wrong.Witness.Families[i].Family == tag {
				wrong.Witness.Families[i].Count++
			}
		}
		_, err = b.RetainRelations(ctx, files, wrong)
		require.ErrorContains(t, err, "relations changed an immutable family")
	}
}

func TestContractsStageRejectsForgedPredecessorRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  []byte
		want string
	}{
		{"absent deletion", pendingNodeKey("absent"), "retained relations deletes an absent row"},
		{"endpoint counter deletion", countKey("external import endpoints"), "invalid retained endpoint counter"},
		{"missing relations rows", nil, "retained relations rows differ from their witness"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b, _, files, _, raw, _, _ := relationsStageFixture(t, FullProfile)
			// Keep the real Relations diff free of primary changes. Dropping
			// the raw Call from the retained tables but not from the build
			// would trip the unclaimed-edge check during the merge.
			require.Equal(t, 1, b.RemoveEdgesExact([]*graph.Edge{raw}))
			relations, err := b.PrepareRelations(ctx, t.TempDir(), files, nil)
			require.NoError(t, err)
			base, err := b.RetainRelations(ctx, files, relations)
			require.NoError(t, err)
			revision := countKey("revisions") // present from Relations onward
			delta := fileGraphCursor{ctx: ctx, options: b.options, paths: base.paths, delta: true}
			t.Cleanup(func() { require.NoError(t, delta.Close()) })
			require.True(t, delta.First())
			require.Equal(t, revision, delta.Key())
			require.False(t, delta.deleted)
			require.False(t, delta.Next())
			require.NoError(t, delta.Error())
			if tc.key == nil {
				base.paths, base.widths = nil, nil // remove only the witnessed revision counter
			} else {
				path := filepath.Join(t.TempDir(), "forged.sst")
				w, err := newTable(path, b.options.MakeWriterOptions(goldLevel, b.db.FormatMajorVersion().MaxTableFormat()))
				require.NoError(t, err)
				require.NoError(t, w.Delete(tc.key))
				require.NoError(t, w.Close())
				info, err := os.Lstat(path)
				require.NoError(t, err)
				widths := sealedTableWidths{path: path, info: info, keyBytes: len(tc.key), rowBytes: len(tc.key)}
				if bytes.Compare(tc.key, revision) < 0 {
					base.paths = append([]string{path}, base.paths...)
					base.widths = append([]sealedTableWidths{widths}, base.widths...)
				} else {
					base.paths = append(base.paths, path)
					base.widths = append(base.widths, widths)
				}
			}
			stage, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(), ContractCoverage{})
			require.ErrorIs(t, err, ErrContractsSeal)
			require.ErrorContains(t, err, tc.want)
			require.Zero(t, stage)
		})
	}
}

func contractsSealFixture(t *testing.T) (*BuildStore, *Head, RelationsBase) {
	t.Helper()
	b, head, files, node, _, _, _ := relationsStageFixture(t, FullProfile)
	changed := *node
	changed.Name = "ChangedName" // Retained Relations deletes the old name index.
	b.AddNode(&changed)
	stage, err := b.PrepareRelations(t.Context(), t.TempDir(), files, nil)
	require.NoError(t, err)
	base, err := b.RetainRelations(t.Context(), files, stage)
	require.NoError(t, err)
	_, err = head.PublishStage(t.Context(), stage)
	require.NoError(t, err)
	return b, head, base
}

func TestContractsSealRetainedPredecessorWidths(t *testing.T) {
	b, _, base := contractsSealFixture(t)
	var rows, deletes int
	for _, retained := range [][]sealedTableWidths{base.files.widths, base.widths} {
		require.NotEmpty(t, retained)
		for _, file := range retained {
			table, err := openGoldTable(t.Context(), file.path, b.options)
			require.NoError(t, err)
			props, err := table.ReadPropertiesBlock(t.Context(), nil)
			require.NoError(t, err)
			i, err := table.NewIter(sstable.NoTransforms, nil, nil, sstable.TableBlobContext{})
			require.NoError(t, err)
			var keyBytes, rowBytes, count int
			for kv := i.First(); kv != nil; kv = i.Next() {
				value, _, err := kv.Value(nil)
				require.NoError(t, err)
				keyBytes = max(keyBytes, len(kv.K.UserKey))
				rowBytes = max(rowBytes, len(kv.K.UserKey)+len(value))
				count++
				if kv.K.Kind() == sstable.InternalKeyKindDelete {
					deletes++
				}
			}
			require.NoError(t, i.Close())
			require.NoError(t, table.Close())
			require.Greater(t, uint64(count), props.NumDataBlocks, "fixture needs a multi-row block")
			require.Equal(t, keyBytes, file.keyBytes)
			require.Equal(t, rowBytes, file.rowBytes)
			rows += count
		}
	}
	require.Positive(t, rows)
	require.Positive(t, deletes)
}

func TestContractsSealRetainedPredecessorBudget(t *testing.T) {
	b, _, base := contractsSealFixture(t)
	ctx := t.Context()
	// Keep a complete serving head separate from the refused build candidate.
	serving, head, prior := contractsSealFixture(t)
	tables, err := serving.PrepareContracts(ctx, t.TempDir(), prior, contractBatches(), ContractCoverage{})
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, tables)
	require.NoError(t, err)
	derived, err := PrepareDeferredDerived(t.TempDir(), tables)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, derived)
	require.NoError(t, err)
	search, err := serving.PrepareSearch(ctx, t.TempDir(), derived.Witness, testHeadIncarnation, func(n *graph.Node) (string, bool) { return n.Name, true })
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, search)
	require.NoError(t, err)
	before, digest, err := head.currentWitness()
	require.NoError(t, err)
	require.Equal(t, StageSearch, before.Stage)
	beforeRows := relationsSavedRows(t, stageRead(t, head))
	require.NotEmpty(t, beforeRows)
	measure := contractsSealBudget{limit: contractsSealWorkspaceBytes}
	required, err := base.reserveSealReaders(ctx, &measure)
	require.NoError(t, err)
	require.Positive(t, required)
	fit := contractsSealBudget{limit: required}
	_, err = base.reserveSealReaders(ctx, &fit)
	require.NoError(t, err)
	require.Equal(t, required, fit.used)

	b.contractsSeal.workspaceBytes = required - 1
	// A seek of the first Relations file must not be attempted on overage.
	// The observer also fires if the preflight call is bypassed entirely.
	seeks := 0
	b.contractsSeal.observe = func(cut string, _, _ uint64) {
		if cut == "predecessor-seek" {
			seeks++
		}
	}
	stage, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(), ContractCoverage{})
	require.Zero(t, seeks)
	require.ErrorIs(t, err, ErrContractsSeal)
	require.ErrorContains(t, err, "retained predecessor readers")
	require.Zero(t, stage)
	require.ErrorContains(t, b.first, "retained predecessor readers")
	second, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(), ContractCoverage{})
	require.ErrorIs(t, err, ErrContractsSeal)
	require.ErrorContains(t, err, "retained predecessor readers")
	require.Zero(t, second)
	err = b.VisitPreparedContractIDs(ctx, tables, func(string) error {
		t.Fatal("ID visitor ran after a seal refusal")
		return nil
	})
	require.ErrorIs(t, err, ErrContractsSeal)
	require.ErrorContains(t, err, "retained predecessor readers")
	after, afterDigest, err := head.currentWitness()
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, digest, afterDigest)
	require.Equal(t, beforeRows, relationsSavedRows(t, stageRead(t, head)))

	// An identical SST at the same retained path is not the retained inode.
	path := base.paths[0]
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.Rename(path, path+".original"))
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	_, err = base.reserveSealReaders(ctx, &measure)
	require.ErrorContains(t, err, "predecessor width provenance")

	wrong := base
	wrong.widths = nil
	_, err = wrong.reserveSealReaders(ctx, &measure)
	require.ErrorContains(t, err, "predecessor width provenance")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = base.reserveSealReaders(canceled, &measure)
	require.ErrorIs(t, err, context.Canceled)
}

func TestContractsSealOversizeSingleton(t *testing.T) {
	budget := contractsSealBudget{rowLimit: 64, limit: contractsSealWorkspaceBytes}
	makeRuns := func() sortedRuns {
		return sortedRuns{dir: t.TempDir(), name: "checked", options: headOptions(), format: sstable.TableFormatPebblev3, limit: 1, budget: &budget}
	}
	s := makeRuns()
	require.ErrorContains(t, s.addCopy([]byte("a"), make([]byte, 16)), "singleton")
	require.Empty(t, s.rows)
	require.Empty(t, s.paths)
	require.NoError(t, s.addCopy([]byte("a"), make([]byte, 15)))
	var saved int
	require.NoError(t, s.merge(t.Context(), func(r row) error {
		saved++
		require.Equal(t, "a", string(r.key))
		require.Len(t, r.value, 15)
		return nil
	}))
	require.Equal(t, 1, saved)

	seal := goldSeal{refs: makeRuns()}
	key := bytes.Repeat([]byte{0}, 7) // Escaping + terminator + actual flag = 17 B.
	require.ErrorContains(t, seal.relation(key, nil, false), "singleton")
	require.Empty(t, seal.refs.rows)
	require.Empty(t, seal.refs.paths)
}

func TestContractsSealMemoryBudget(t *testing.T) {
	run := func(t *testing.T, spill int) ([]row, Witness, int) {
		t.Helper()
		b, head, base := contractsSealFixture(t)
		counts := make(map[string]int)
		b.contractsSeal.spillBytes = spill
		b.contractsSeal.observe = func(cut string, used, peak uint64) {
			counts[cut]++
			require.LessOrEqual(t, used, peak)
			require.LessOrEqual(t, peak, uint64(contractsSealWorkspaceBytes))
		}
		stage, err := b.PrepareContracts(t.Context(), t.TempDir(), base, contractBatches(RebuildContractBatch{Nodes: []*graph.Node{testContractRow()}}), ContractCoverage{})
		require.NoError(t, err)
		_, err = head.PublishStage(t.Context(), stage)
		require.NoError(t, err)
		saved := relationsSavedRows(t, stageRead(t, head))
		require.NotEmpty(t, saved)
		var ids []string
		require.NoError(t, b.VisitPreparedContractIDs(t.Context(), stage, func(id string) error {
			ids = append(ids, id)
			return nil
		}))
		require.Equal(t, []string{testContractRow().ID}, ids)
		return saved, stage.Witness, counts["threshold-spill"]
	}
	want, wantWitness, unforced := run(t, goldBufferBytes)
	got, gotWitness, forced := run(t, 1)
	require.Zero(t, unforced)
	require.Greater(t, forced, 1)
	require.Equal(t, want, got)
	require.Equal(t, wantWitness, gotWitness)

	t.Run("writer-close", func(t *testing.T) {
		budget := contractsSealBudget{rowLimit: contractsSealRowBytes, limit: contractsSealWorkspaceBytes}
		s := sortedRuns{dir: t.TempDir(), name: "contracts-refs", options: headOptions(), format: sstable.TableFormatPebblev3, limit: goldBufferBytes, budget: &budget}
		value := make([]byte, sealBlockBytes)
		charge := sealWriterCharge{budget: &budget}
		var prev []byte
		for n := range 2048 {
			key := []byte(fmt.Sprintf("same-prefix-long-enough-%06d", n))
			require.NoError(t, s.addCopy(key, value))
			charge = charge.prospective(prev, key, value)
			prev = key
		}
		// A live diff reservation cannot also pay for the scratch writer.
		diff := sealWriterCharge{budget: &budget, compressed: true}
		require.NoError(t, diff.reserve(diff.prospective(nil, []byte("old"), nil)))
		defer diff.release()
		path := filepath.Join(s.dir, "refs.sst")
		budget.limit = budget.used + charge.workspace() - 1
		require.ErrorContains(t, s.writeRun(path), "fresh writer and close")
		_, err := os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
		budget.limit++
		require.NoError(t, s.writeRun(path))
		require.Equal(t, budget.limit, budget.peak)
		table, err := openGoldTable(t.Context(), path, s.options)
		require.NoError(t, err)
		defer func() { require.NoError(t, table.Close()) }()
		props, err := table.ReadPropertiesBlock(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, uint64(2048), props.NumEntries)
		require.Greater(t, props.IndexPartitions, uint64(1), "fixture needs a real lower partition rollover")
	})

	for _, name := range []string{"contracts", "contracts-refs"} {
		t.Run(name, func(t *testing.T) {
			budget := contractsSealBudget{rowLimit: goldBufferBytes, limit: contractsSealWorkspaceBytes}
			s := sortedRuns{dir: t.TempDir(), name: name, options: headOptions(), format: sstable.TableFormatPebblev3, limit: 1, budget: &budget}
			for _, key := range []string{"a", "b"} {
				require.NoError(t, s.addCopy([]byte(key), []byte("value")))
			}
			require.Len(t, s.paths, 1) // A real threshold flush, not only the final drain.
			require.NoError(t, s.flush())
			require.Len(t, s.paths, 2)
			required, err := s.sealReaderCharge(t.Context())
			require.NoError(t, err)
			budget.limit = budget.used + required - 1
			visited := 0
			visit := func(row) error { visited++; return nil }
			require.ErrorContains(t, s.merge(t.Context(), visit), "run readers")
			require.Zero(t, visited)
			budget.limit++
			require.NoError(t, s.merge(t.Context(), visit))
			require.Equal(t, 2, visited)
		})
	}
}

func TestContractsSealReceipt(t *testing.T) {
	b, _, base := contractsSealFixture(t)
	b.contractsSeal.spillBytes = 1
	var cuts []ContractsSealCut
	var receipt ContractsSealReceipt
	ctx := WithContractsSealObserver(t.Context(), func(cut ContractsSealCut) {
		cuts = append(cuts, cut)
		if cut.Receipt != nil {
			receipt = *cut.Receipt
		}
	})
	dir := t.TempDir()
	stage, err := b.PrepareContracts(ctx, dir, base, contractBatches(RebuildContractBatch{Nodes: []*graph.Node{testContractRow()}}), ContractCoverage{})
	require.NoError(t, err)
	require.NotEmpty(t, stage.Files)
	off, _, offBase := contractsSealFixture(t)
	off.contractsSeal.spillBytes = 1
	unobserved, err := off.PrepareContracts(t.Context(), t.TempDir(), offBase, contractBatches(RebuildContractBatch{Nodes: []*graph.Node{testContractRow()}}), ContractCoverage{})
	require.NoError(t, err)
	require.Equal(t, unobserved.Witness, stage.Witness)
	require.Equal(t, unobserved.Files, stage.Files)

	// Measure the saved properties from the actual fixtures, independent of the
	// telemetry hooks. Scratch and output are different files in the same dir.
	read := func(paths []string) (rows, deletes, indexBytes, largestIndex uint64) {
		t.Helper()
		for _, path := range paths {
			table, err := openGoldTable(ctx, path, b.options)
			require.NoError(t, err)
			p, err := table.ReadPropertiesBlock(ctx, nil)
			require.NoError(t, err)
			require.NoError(t, table.Close())
			rows += p.NumEntries
			deletes += p.NumDeletions
			indexBytes += p.IndexSize
			largestIndex = max(largestIndex, p.IndexSize)
		}
		return rows, deletes, indexBytes, largestIndex
	}
	check := func(saved ContractsSealSSTStats, paths []string) {
		t.Helper()
		require.NotEmpty(t, paths)
		rows, deletes, indexBytes, largestIndex := read(paths)
		require.Positive(t, rows)
		require.Positive(t, indexBytes)
		require.Equal(t, uint64(len(paths)), saved.Tables)
		require.Equal(t, rows, saved.Rows)
		require.Equal(t, deletes, saved.Deletes)
		require.Equal(t, indexBytes, saved.IndexBytes)
		require.Equal(t, largestIndex, saved.MaxIndexBytes)
		require.Positive(t, saved.MaxKeyBytes)
		require.GreaterOrEqual(t, saved.MaxRowBytes, saved.MaxKeyBytes)
	}
	check(receipt.FileGraph, base.files.paths)
	check(receipt.Relations, base.paths)
	require.Positive(t, receipt.Relations.Deletes)
	for _, name := range []string{"contracts", "contracts-refs", "gold"} {
		paths, err := filepath.Glob(filepath.Join(dir, name+"-[0-9]*.sst"))
		require.NoError(t, err)
		stats := receipt.Diff
		if name == "contracts" {
			stats = receipt.Gold
		} else if name == "contracts-refs" {
			stats = receipt.Refs
		}
		check(stats, paths)
		require.Positive(t, stats.MaxRawChargeBytes)
		require.GreaterOrEqual(t, stats.MaxTableKeyBytes, stats.MaxKeyBytes)
		if name != "gold" {
			require.Positive(t, stats.ThresholdRuns)
			require.Equal(t, stats.Tables-1, stats.ThresholdRuns, "exclude the final drain")
		}
	}

	require.NotEmpty(t, cuts)
	require.Equal(t, "entry", cuts[0].Name)
	require.Equal(t, "exit", cuts[len(cuts)-1].Name)
	seen := make(map[string]bool)
	var peak uint64
	for _, cut := range cuts {
		seen[cut.Name] = true
		require.Equal(t, uint64(contractsSealWorkspaceBytes), cut.CapBytes)
		require.LessOrEqual(t, cut.UsedBytes, cut.PeakBytes)
		require.LessOrEqual(t, cut.PeakBytes, cut.CapBytes)
		require.GreaterOrEqual(t, cut.PeakBytes, peak)
		peak = cut.PeakBytes
		switch cut.Name {
		case "predecessor-seek":
			require.Equal(t, uint64(1), cut.Iterators)
		case "contracts-readers-live", "contracts-refs-readers-live", "contracts-transition", "contracts-refs-transition":
			require.Positive(t, cut.Iterators)
		case "contracts-run-close", "contracts-refs-run-close", "contracts-diff-close":
			require.Positive(t, cut.Writers)
		case "exit":
			require.Equal(t, cuts[0].UsedBytes, cut.UsedBytes)
			require.Zero(t, cut.Writers)
			require.Zero(t, cut.Iterators)
		}
	}
	for _, cut := range []string{"predecessor-seek", "contracts-readers-live", "contracts-refs-readers-live", "contracts-transition", "contracts-refs-transition", "contracts-run-close", "contracts-refs-run-close", "contracts-diff-close"} {
		require.True(t, seen[cut], cut)
	}
	require.Positive(t, peak)
}

func TestContractsSealFlushedEdgeValues(t *testing.T) {
	ctx := t.Context()
	b, _, files, node, _, _, _ := relationsStageFixture(t, FullProfile)
	opts := pendingOptions(nil)
	opts.CacheSize = 32 << 10
	// The existing pending DB was created without a WAL. Flush before
	// closing it, then reopen just that DB with a smaller block cache.
	pendingPath := filepath.Join(b.scratchParent, "pending")
	require.NoError(t, b.pending.Flush())
	require.NoError(t, b.pending.Close())
	opts.ErrorIfExists = false
	pending, err := pebble.Open(pendingPath, opts)
	require.NoError(t, err)
	b.pending = pending
	for i := range 128 {
		target := fmt.Sprintf("unresolved::call-%04d-%s", i, strings.Repeat("x", 512))
		b.AddEdge(&graph.Edge{From: node.ID, To: target, Kind: graph.EdgeCalls, FilePath: node.FilePath, Line: i + 3})
	}
	require.NoError(t, b.first)
	require.NoError(t, b.pending.Flush())
	stage, err := b.PrepareRelations(ctx, t.TempDir(), files, nil)
	require.NoError(t, err)
	require.NotEmpty(t, stage.Files)
	require.NoError(t, b.Publish(ctx))
	snapshot, err := b.OpenSnapshot()
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	require.Len(t, snapshot.GetOutEdges(node.ID), 129)
}

func TestContractsSealDerivedKeysBeforeGrowth(t *testing.T) {
	n := &graph.Node{ID: strings.Repeat("a", 256), Name: strings.Repeat("Ab\x00é", 64), Kind: graph.KindImport}
	b := &contractsSealBudget{limit: 1, rowLimit: contractsSealRowBytes}
	var calls int
	visit := func([]byte) error { calls++; return nil }
	require.ErrorContains(t, visitNodeIndexKeys(n, b, visit), "name grams")
	require.Zero(t, calls)
	require.Zero(t, b.used)
	b.limit = contractsSealWorkspaceBytes
	var seen [][]byte
	require.NoError(t, visitNodeIndexKeys(n, b, func(key []byte) error {
		seen = append(seen, bytes.Clone(key))
		return nil
	}))
	require.ElementsMatch(t, nodeIndexKeys(n), seen)
	require.Zero(t, b.used)
}

func TestContractsSealDiffRotation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		raw, rows uint64
	}{
		{"raw", 256, sealTableRows},
		{"entries", goldBufferBytes, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, maxTables := range []int{1, 2} {
				budget := contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes, tableBytes: tc.raw, tableRows: tc.rows}
				s := sortedRuns{dir: t.TempDir(), name: "contracts", options: headOptions(), format: sstable.TableFormatPebblev3, limit: goldBufferBytes, budget: &budget}
				for _, key := range []string{"a", "b"} {
					require.NoError(t, s.addCopy([]byte(key), make([]byte, 207))) // Exactly 256 B including the row slot.
				}
				paths, err := writeCheckedGoldDiff(t.Context(), nil, &s, maxTables, func(row) error { return nil }, func(context.Context) error { return nil }, nil)
				if maxTables == 1 {
					require.ErrorIs(t, err, ErrStageTableLimit)
					require.Empty(t, paths)
				} else {
					require.NoError(t, err)
					require.Len(t, paths, 2)
				}
				for i := range maxTables {
					table, err := openGoldTable(t.Context(), filepath.Join(s.dir, fmt.Sprintf("gold-%04d.sst", i)), s.options)
					require.NoError(t, err)
					p, err := table.ReadPropertiesBlock(t.Context(), nil)
					require.NoError(t, err)
					require.NoError(t, table.Close())
					require.Equal(t, uint64(1), p.NumEntries, "reject or rotate before the second write")
				}
				s.release()
				require.Zero(t, budget.used)
			}
		})
	}
}

func TestContractsSealBudgetUnwind(t *testing.T) {
	budget := contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes}
	s := sortedRuns{dir: t.TempDir(), name: "contracts", options: headOptions(), format: sstable.TableFormatPebblev3, limit: goldBufferBytes, budget: &budget}
	require.Panics(t, func() {
		_ = s.addSized(1, 1, func(row) { panic("stop filling row") })
	})
	require.Zero(t, budget.used)
	require.NoError(t, s.addCopy([]byte("a"), []byte("a")))
	before := budget.used
	budget.limit = before + uint64(len(s.dir)+len(s.name)+256)
	require.ErrorContains(t, s.flush(), "fresh writer and close")
	require.Equal(t, before, budget.used, "failed flush rolls back path allocation")
	budget.limit = contractsSealWorkspaceBytes
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.merge(ctx, func(row) error {
		t.Fatal("visited after cancellation")
		return nil
	}), context.Canceled)
	s.release()
	require.Zero(t, budget.used)
}

func TestContractsSealLiveDiffAndRefs(t *testing.T) {
	_, _, base := contractsSealFixture(t)
	dir := t.TempDir()
	stats := &ContractsSealReceipt{}
	var overlap bool
	var cuts []string
	budget := contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes, receipt: stats,
		report: func(cut ContractsSealCut) {
			cuts = append(cuts, cut.Name)
			if cut.Name == "contracts-refs-run-close" && cut.Writers == 2 {
				require.Equal(t, uint64(3), cut.Iterators, "one Gold run and both retained predecessors")
				path := filepath.Join(dir, "contracts-refs-0000.sst")
				table, err := openGoldTable(t.Context(), path, headOptions())
				require.NoError(t, err, "refs-close cut must see a readable completed SST")
				p, err := table.ReadPropertiesBlock(t.Context(), nil)
				require.NoError(t, err)
				require.NoError(t, table.Close())
				require.Equal(t, uint64(1), p.NumEntries)
				overlap = true
			}
		},
	}
	old := base.cursor(t.Context())
	old.base.sealBudget, old.delta.sealBudget = &budget, &budget
	gold := sortedRuns{dir: dir, name: "contracts", options: headOptions(), format: sstable.TableFormatPebblev3, limit: goldBufferBytes, budget: &budget, sstStats: &stats.Gold}
	refs := sortedRuns{dir: dir, name: "contracts-refs", options: gold.options, format: gold.format, limit: 1, budget: &budget, sstStats: &stats.Refs}
	// Both rows sort before every predecessor family. The first opens the
	// diff writer; the second spills refs before either base cursor moves.
	for _, key := range []string{"!", "."} {
		require.NoError(t, gold.addCopy([]byte(key), []byte(key)))
	}
	paths, err := writeCheckedGoldDiff(t.Context(), old, &gold, 1, func(r row) error {
		return refs.addCopy(r.key, r.value)
	}, func(ctx context.Context) error { return refs.merge(ctx, func(row) error { return nil }) }, nil)
	require.NoError(t, err)
	require.Len(t, paths, 1)
	require.Equal(t, uint64(2), stats.Diff.Rows-stats.Diff.Deletes)
	require.Positive(t, stats.Diff.Deletes)
	require.Equal(t, uint64(2), stats.Refs.Tables)
	require.True(t, overlap)
	want := []string{"contracts-merge", "contracts-readers-live", "contracts-refs-run-close", "threshold-spill", "contracts-diff-close", "contracts-refs-merge", "contracts-refs-readers-live"}
	for _, cut := range cuts {
		if len(want) != 0 && cut == want[0] {
			want = want[1:]
		}
	}
	require.Empty(t, want, "expected ordered cut subsequence; observed %v", cuts)
	gold.release()
	refs.release()
	require.Zero(t, budget.used)
}

// Long common prefixes do not make every row's full key live in the root.
// Reproduce the wide env identities from the native producer without a parser.
func TestContractsSealWideProducerRows(t *testing.T) {
	b, head, base := contractsSealFixture(t)
	const envCount = 80
	nodes := make([]*graph.Node, 0, envCount)
	for i := range envCount {
		literal := fmt.Sprintf("V%03d%s", i, strings.Repeat("X", 8192))
		id := "env::" + literal
		nodes = append(nodes, &graph.Node{ID: id, Name: id, Kind: graph.KindContract, Language: "contract", FilePath: "old.go",
			Meta: map[string]any{"type": "env", "role": "provider", "contract_meta": map[string]any{"var": literal}}})
	}
	var peak uint64
	var receipt *ContractsSealReceipt
	ctx := WithContractsSealObserver(t.Context(), func(cut ContractsSealCut) {
		peak = max(peak, cut.PeakBytes)
		if cut.Name == "exit" {
			receipt = cut.Receipt
			require.Zero(t, cut.UsedBytes)
		}
	})
	stage, err := b.PrepareContracts(ctx, t.TempDir(), base, contractBatches(RebuildContractBatch{Nodes: nodes}), ContractCoverage{})
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, stage)
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Greater(t, receipt.Gold.Rows, uint64(envCount*25), "real expanded name index")
	require.GreaterOrEqual(t, receipt.Refs.Tables, uint64(2), "real threshold spill plus drain")
	require.GreaterOrEqual(t, receipt.Diff.MaxKeyBytes, uint64(2*len(nodes[0].ID)), "real long exact-name key")
	// This is a test assertion, not an admission limit. Leave headroom above
	// the actual row buffers and the one-copy roots and lower partitions.
	require.Less(t, peak, uint64(384<<20))
	var ids int
	require.NoError(t, b.VisitPreparedContractIDs(ctx, stage, func(string) error {
		ids++
		return nil
	}))
	require.Equal(t, envCount, ids)
}

func TestContractsSealSeparatorReservation(t *testing.T) {
	shared := strings.Repeat("x", 8192)
	for _, tc := range []struct {
		name, prev, next string
	}{
		{"long-shared-prefix", shared + "a-tail", shared + "b-tail"},
		{"adjacent-last-byte", shared + "a", shared + "b"},
		{"ff-suffix", "a\xff\xff", "b"},
		{"ff-prefix", "\xff\xffa-tail", "\xff\xffb-tail"},
		{"all-ff", "\xff\xff", "\xff\xff\xff"},
		{"key-is-prefix", shared, shared + "suffix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev, next := []byte(tc.prev), []byte(tc.next)
			cmp := pebble.DefaultComparer
			require.Negative(t, cmp.Compare(prev, next))
			a := pebble.MakeInternalKey(prev, 0, pebble.InternalKeyKindSet)
			b := pebble.MakeInternalKey(next, 0, pebble.InternalKeyKindSet)
			sep := a.Separator(cmp.Compare, cmp.Separator, nil, b)
			var charge sealWriterCharge
			charge = charge.prospective(nil, prev, nil)
			end := a.Successor(cmp.Compare, cmp.Successor, nil)
			require.GreaterOrEqual(t, charge.lastSep, uint64(len(end.UserKey)), "single-row EOF separator")
			charge = charge.prospective(prev, next, nil)
			require.GreaterOrEqual(t, charge.sepBytes, uint64(len(sep.UserKey)), "lower index separator sum")
			require.GreaterOrEqual(t, charge.maxSep, uint64(len(sep.UserKey)), "lower index separator maximum")
			end = b.Successor(cmp.Compare, cmp.Successor, nil)
			require.GreaterOrEqual(t, charge.lastSep, uint64(len(end.UserKey)), "final EOF separator")
		})
	}
}
