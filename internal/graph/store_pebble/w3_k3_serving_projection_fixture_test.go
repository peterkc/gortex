// Disposable R51 fixture controls. No ambient producer or DB path is used.
package store_pebble

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

func w3K3ProjectionFixtureInput(t *testing.T, dir, name string, raw []byte) w3K3EdgeInput {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, raw, 0600))
	return w3K3EdgeInput{Path: path, SHA: fmt.Sprintf("%x", sha256.Sum256(raw)), Size: int64(len(raw))}
}

func w3K3ProjectionFixturePhysical(t *testing.T, dir, name string, rows []row) w3K3EdgeInput {
	t.Helper()
	var raw bytes.Buffer
	out := gzip.NewWriter(&raw)
	enc := json.NewEncoder(out)
	for _, r := range rows {
		require.NoError(t, enc.Encode([2]any{hex.EncodeToString(r.key), r.value}))
	}
	require.NoError(t, out.Close())
	return w3K3ProjectionFixtureInput(t, dir, name, raw.Bytes())
}

type w3K3ProjectionFixture struct {
	spec w3K3ProjectionSpec
	good []row
	stage Witness
}

const w3K3FixtureOwnerID = "repo::T"
const w3K3FixtureEdgeFile = "other.go"

// Build expected test observations with the actual Product writer on a new
// disposable Pebble head. Mutations apply only after that writer finishes.
func w3K3ProjectionBuildFixture(t *testing.T, arm, cut string, empty bool) w3K3ProjectionFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dir := filepath.Join(root, arm)
	require.NoError(t, os.Mkdir(dir, 0700))
	b, err := OpenBuild(filepath.Join(root, "fixture-head"), FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	node := &graph.Node{ID: w3K3FixtureOwnerID, Kind: graph.KindType, Name: "ÅÅf", QualName: "pkg.T", FilePath: "actual.go", StartLine: 1, Language: "go", Meta: map[string]any{"k": int64(7)}}
	file := &graph.Node{ID: w3K3FixtureEdgeFile, Kind: graph.KindFile, Name: "file", FilePath: w3K3FixtureEdgeFile, RepoPrefix: "other", Language: "go"}
	doc := &graph.Node{ID: "doc", Kind: graph.KindDoc, Name: "", RepoPrefix: "other", Meta: map[string]any{"data_class": "content"}}
	seed := &graph.Node{ID: "dep::dep", Kind: graph.KindContract, Name: "dep::dep", FilePath: "go.mod", Language: "contract", Meta: map[string]any{"role": string(contracts.RoleConsumer), "type": string(contracts.ContractDependency)}}
	edge := &graph.Edge{From: node.ID, To: file.ID, Kind: graph.EdgeCalls, FilePath: file.FilePath, Line: 7, Origin: graph.OriginASTResolved, Confidence: 1, Meta: map[string]any{"k": int64(7)}}
	if !empty {
		for _, n := range []*graph.Node{node, file, doc, seed} {
			raw, err := encodeNode(n)
			require.NoError(t, err)
			require.NoError(t, b.pending.Set(pendingNodeKey(n.ID), raw, pebble.NoSync))
		}
		raw, err := encodeEdge(edge)
		require.NoError(t, err)
		require.NoError(t, b.pending.Set(pendingEdgeKey(edge), raw, pebble.NoSync))
	}
	var privateRows []row
	require.NoError(t, pendingVisit(t.Context(), b.pending, nil, func(r row) error {
		privateRows = append(privateRows, row{key: bytes.Clone(r.key), value: bytes.Clone(r.value)})
		return nil
	}))
	private := w3K3ProjectionFixturePhysical(t, dir, "post-restore-physical.ndjson.gz", privateRows)
	stage := Witness{Input: HeadDigest{1}, Recipe: HeadDigest{2}, FrozenInputs: HeadDigest{3}, Profile: FullProfile, Stage: StageRelations, Relations:&RelationCoverage{IsolationChecked:true, DeferredLanguages:[]string{"gitignore", "json", "yaml"}}}
	writerStage := StageRelations
	var batch *w3K3EdgeInput
	if cut == "publication" {
		stage.Stage, stage.Contracts, stage.Unsupported = StageSearch, &ContractCoverage{}, deferredFamilies(true)
		writerStage = StageContracts
		if !empty {
			added := &graph.Node{ID:"http::api", Kind:graph.KindContract, Name:"api", FilePath:"actual.go", Language:"contract", Meta:map[string]any{"k":int64(7), "empty":[]any{}, "typed_nil":map[string]any(nil)}}
			replace := *seed
			replace.FilePath = "other.go"
			replace.Meta = map[string]any{"role":string(contracts.RoleConsumer), "type":string(contracts.ContractDependency), "version":"1"}
			newEdge := &graph.Edge{From:node.ID, To:added.ID, Kind:graph.EdgeProvides, FilePath:node.FilePath, Line:8, Confidence:1, Meta:map[string]any{"k":int64(7)}}
			ignored := *edge
			ignored.Origin = graph.OriginASTInferred // pending key deliberately unchanged
			ignored.Meta = map[string]any{"via":"spring.Bean"}
			shape := &contracts.Shape{Kind:"struct", Fields:[]contracts.ShapeField{{Name:"value", Type:"string"}}}
			fixtureBatch := RebuildContractBatch{Nodes:[]*graph.Node{added, &replace}, Edges:[]*graph.Edge{newEdge, &ignored}, Shapes:map[string]*contracts.Shape{node.ID:shape}}
			var bytesBuffer bytes.Buffer
			enc := json.NewEncoder(&bytesBuffer)
			for i, n := range fixtureBatch.Nodes {
				tree := []any{"map[string]interface {}", false, map[string]any{"k":[]any{"int64",7}, "empty":[]any{"[]interface {}",false,[]any{}}, "typed_nil":[]any{"map[string]interface {}",true,map[string]any{}}}}
				if i == 1 {
					tree[2] = map[string]any{"role":[]any{"string",n.Meta["role"]}, "type":[]any{"string",n.Meta["type"]}, "version":[]any{"string","1"}}
				}
				require.NoError(t, enc.Encode([]any{"N", n.ID, map[string]any{"node":n, "meta_types":tree}}))
			}
			for i, e := range fixtureBatch.Edges {
				body, err := w3K3ProjectionEdgeBody(e)
				require.NoError(t, err)
				tree := []any{"map[string]interface {}",false,map[string]any{"k":[]any{"int64",7}}}
				if i == 1 {
					tree[2] = map[string]any{"via":[]any{"string","spring.Bean"}}
				}
				require.NoError(t, enc.Encode([]any{"E", w3K3EdgeLogicalKey(e), map[string]any{"edge":json.RawMessage(body),"meta_types":tree}}))
			}
			require.NoError(t, enc.Encode([]any{"shape", node.ID, shape}))
			file := w3K3ProjectionFixtureInput(t, dir, "contract-batches.ndjson", bytesBuffer.Bytes())
			batch = &file
			require.NoError(t, b.writeContractBatch(t.Context(), fixtureBatch, nil))
		}
	}
	gold := sortedRuns{dir: root, name: "fixture", options: b.options, format: b.db.FormatMajorVersion().MaxTableFormat(), limit: goldBufferBytes}
	require.NoError(t, b.writeRows(t.Context(), &gold, writerStage))
	var rows []row
	var logical bytes.Buffer
	enc := json.NewEncoder(&logical)
	require.NoError(t, gold.merge(t.Context(), func(r row) error {
		rows = append(rows, row{key: bytes.Clone(r.key), value: bytes.Clone(r.value)})
		switch {
		case r.key[0] == familyNode:
			n, err := decodeNode(r.value)
			require.NoError(t, err)
			return enc.Encode([]any{"N",n.ID,n})
		case bytes.HasPrefix(r.key, []byte{familyEdge,edgeOut}):
			e, err := decodeEdge(r.value)
			require.NoError(t, err)
			body, err := w3K3ProjectionEdgeBody(e)
			require.NoError(t, err)
			return enc.Encode([]any{"E",w3K3EdgeLogicalKey(e),json.RawMessage(body)})
		}
		return nil
	}))
	spill := 1<<20
	if arm == "PRODUCT-1" {
		spill = 1
	}
	spec := w3K3ProjectionSpec{Arm:arm, Cut:cut, Spill:spill, Private:private,
		Batch:batch, BatchAbsent:cut == "publication" && empty,
		Logical:w3K3ProjectionFixtureInput(t, dir, cut+".ndjson", logical.Bytes())}
	return w3K3ProjectionFixture{spec:spec, good:rows, stage:stage}
}

// Seal even wrong observations, to ensure the test depends on independent
// custody, not on a stale receipt. The witness is consistent with wrong rows.
func (f w3K3ProjectionFixture) seal(t *testing.T, rows []row) w3K3ProjectionSpec {
	t.Helper()
	spec, w := f.spec, f.stage
	dir := filepath.Dir(spec.Logical.Path)
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a,b row) int { return bytes.Compare(a.key,b.key) })
	stream := goldWitness{digest:blake3.New()}
	for _, r := range rows {
		stream.add(r)
	}
	stream.flush()
	w.Families = stream.families
	wire, err := encodeWitness(w)
	require.NoError(t, err)
	rows = append(rows, row{key:publicationWitnessKey, value:wire})
	body, err := json.Marshal(w)
	require.NoError(t, err)
	spec.Witness = w3K3ProjectionFixtureInput(t, dir, spec.Cut+"-witness.ndjson", append(body,'\n'))
	spec.Physical = w3K3ProjectionFixturePhysical(t, dir, spec.Cut+"-physical.ndjson.gz", rows)
	return spec
}

func w3K3ProjectionRequireStop(t *testing.T, spec w3K3ProjectionSpec, reason string) {
	t.Helper()
	got, err := w3K3ProjectionCheck(spec)
	require.ErrorContains(t, err, reason)
	require.Zero(t, got)
}

func TestW3K3ServingProjection(t *testing.T) {
	for _, arm := range []string{"PRODUCT", "PRODUCT-1"} {
		for _, cut := range []string{"published-relations", "publication"} {
			t.Run(arm+"/"+cut, func(t *testing.T) {
				for _, empty := range []bool{false,true} {
					name := "built-nonempty"
					if empty {
						name = "built-empty"
					}
					t.Run(name, func(t *testing.T) {
						f := w3K3ProjectionBuildFixture(t,arm,cut,empty)
						got, err := w3K3ProjectionCheck(f.seal(t,f.good))
						require.NoError(t,err)
						require.Equal(t,1,got.Carried) // exact revisions=0 is still written
						require.Equal(t,1,got.Families["W"])
						if empty {
							for _, family := range []string{"C","E","F","K","M","N","R","T"} {
								require.Zero(t,got.Families[family],family)
							}
							rows := append(slices.Clone(f.good), row{key:countKey("nodes"), value:encodeCount(0)})
							w3K3ProjectionRequireStop(t,f.seal(t,rows),"unexpected ordinary or foreign C")
							return
						}
						if cut == "publication" {
							require.Equal(t,[5]int{2,2,2,2,2},got.Edges)
							require.Equal(t,5,got.Families["N"])
							require.Equal(t,1,got.Families["T"])
						} else {
							require.Equal(t,[5]int{1,1,1,1,1},got.Edges)
							require.Equal(t,4,got.Families["N"])
							require.Zero(t,got.Families["T"])
						}
						// Both arms present, independently, the same wrong value.
						rows := slices.Clone(f.good)
						for i, r := range rows {
							if bytes.Equal(r.key,countKey("repo edges","")) {
								rows[i].value = encodeCount(77)
							}
						}
						w3K3ProjectionRequireStop(t,f.seal(t,rows),"wrong ordinary C value")
					})
				}
			})
		}
	}
}

func TestW3K3ServingProjectionRejects(t *testing.T) {
	f := w3K3ProjectionBuildFixture(t,"PRODUCT","publication",false)
	selectRow := func(rows []row, pred func(row) bool) int {
		i := slices.IndexFunc(rows,pred)
		require.NotEqual(t,-1,i)
		return i
	}
	exact := func(key []byte) func(row) bool { return func(r row) bool { return bytes.Equal(r.key,key) } }
	family := func(tag byte) func(row) bool { return func(r row) bool { return r.key[0] == tag } }
	edgeFamily := func(tag byte) func(row) bool { return func(r row) bool { return bytes.HasPrefix(r.key,[]byte{familyEdge,tag}) } }
	for _, tc := range []struct {
		name string
		row func(row) bool
		change func(rows []row, i int) []row
		want string
	}{
		{"missing-F",family(familyFile),func(rows []row,i int) []row {return slices.Delete(rows,i,i+1)},"missing F rows"},
		{"missing-adjacency",exact(countKey("out total",w3K3FixtureOwnerID)),func(rows []row,i int) []row {return slices.Delete(rows,i,i+1)},"missing C rows"},
		{"missing-E4",edgeFamily(edgeOutKind),func(rows []row,i int) []row {return slices.Delete(rows,i,i+1)},"missing E rows"},
		{"extra-N",exact(pendingNodeKey(w3K3FixtureOwnerID)),func(rows []row,i int) []row {return append(rows,row{key:pendingNodeKey("foreign"),value:rows[i].value})},"unexpected N key"},
		{"duplicate-N",family(familyNode),func(rows []row,i int) []row {return append(rows,rows[i])},"duplicate or unordered physical key"},
		{"foreign-M",family(familyName),func(rows []row,i int) []row {return append(rows,row{key:[]byte{'M',255},value:rows[i].value})},"unexpected M index key or owner"},
		{"wrong-F-owner",family(familyFile),func(rows []row,i int) []row {rows[i].value=[]byte("foreign"); return rows},"unexpected F index key or owner"},
		{"wrong-M-owner",family(familyName),func(rows []row,i int) []row {rows[i].value=[]byte(w3K3FixtureOwnerID+"x"); return rows},"unexpected M index key or owner"},
		{"wrong-R-owner",family(familyRepo),func(rows []row,i int) []row {rows[i].value=[]byte("foreign"); return rows},"unexpected R index key or owner"},
		{"wrong-K-owner",family(familyNodeKind),func(rows []row,i int) []row {rows[i].value=[]byte("foreign"); return rows},"unexpected K index key or owner"},
		{"foreign-E",edgeFamily(edgeOut),func(rows []row,i int) []row {k:=bytes.Clone(rows[i].key); k[1]=6; return append(rows,row{key:k,value:rows[i].value})},"foreign E family"},
		{"wrong-E5-pointer",edgeFamily(edgeKind),func(rows []row,i int) []row {rows[i].value=[]byte("not the pointer"); return rows},"unexpected E5 index key"},
		{"wrong-node-byte-sum",exact(countKey("repo node bytes","")),func(rows []row,i int) []row {n,err:=decodeCount(rows[i].value); require.NoError(t,err); rows[i].value=encodeCount(n-1); return rows},"wrong ordinary C value"},
		{"wrong-edge-byte-sum",exact(countKey("repo edge bytes","")),func(rows []row,i int) []row {n,err:=decodeCount(rows[i].value); require.NoError(t,err); rows[i].value=encodeCount(n-1); return rows},"wrong ordinary C value"},
		{"malformed-C",exact(countKey("nodes")),func(rows []row,i int) []row {rows[i].value=[]byte{5}; return rows},"wrong ordinary C value"},
		{"wrong-N-field",exact(pendingNodeKey(w3K3FixtureOwnerID)),func(rows []row,i int) []row {
			n,err:=decodeNode(rows[i].value)
			require.NoError(t,err)
			n.StartColumn++
			rows[i].value,err=encodeNode(n)
			require.NoError(t,err)
			return rows
		},"wrong typed primary bytes"},
		{"wrong-N-type-same-JSON",exact(pendingNodeKey(w3K3FixtureOwnerID)),func(rows []row,i int) []row {
			n,err:=decodeNode(rows[i].value)
			require.NoError(t,err)
			before,err:=json.Marshal(n)
			require.NoError(t,err)
			n.Meta["k"]=int(7)
			after,err:=json.Marshal(n)
			require.NoError(t,err)
			require.Equal(t,before,after)
			saved:=rows[i].value
			rows[i].value,err=encodeNode(n)
			require.NoError(t,err)
			require.NotEqual(t,saved,rows[i].value)
			return rows
		},"wrong typed primary bytes"},
		{"wrong-E1-type-and-mirrors-same-JSON",edgeFamily(edgeOut),func(rows []row,i int) []row {
			for _, r := range rows {
				if bytes.HasPrefix(r.key,[]byte{familyEdge,edgeOut}) {
					e,err:=decodeEdge(r.value)
					require.NoError(t,err)
					if e.Kind == graph.EdgeCalls {
						i=selectRow(rows,exact(r.key))
						break
					}
				}
			}
			e,err:=decodeEdge(rows[i].value)
			require.NoError(t,err)
			before,err:=w3K3ProjectionEdgeBody(e)
			require.NoError(t,err)
			e.Meta["k"]=int(7)
			after,err:=w3K3ProjectionEdgeBody(e)
			require.NoError(t,err)
			require.Equal(t,before,after)
			replacement,err:=encodeEdge(e)
			require.NoError(t,err)
			saved:=rows[i].value
			require.NotEqual(t,saved,replacement)
			changed:=0
			for i,r:=range rows {
				if r.key[0] == familyEdge && bytes.Equal(r.value,saved) {
					rows[i].value=replacement
					changed++
				}
			}
			require.Equal(t,4,changed)
			return rows
		},"unexpected E1 key or wrong typed primary bytes"},
		{"wrong-new-contract-N-type",exact(pendingNodeKey("http::api")),func(rows []row,i int) []row {
			n,err:=decodeNode(rows[i].value)
			require.NoError(t,err)
			n.Meta["k"]=int(7)
			rows[i].value,err=encodeNodeRecord(n,appendContractRowMetadata)
			require.NoError(t,err)
			return rows
		},"unexpected N key or wrong typed primary bytes"},
	} {
		t.Run(tc.name,func(t *testing.T) {
			rows:=slices.Clone(f.good)
			w3K3ProjectionRequireStop(t,f.seal(t,tc.change(rows,selectRow(rows,tc.row))),tc.want)
		})
	}

	t.Run("strict-carried-boundary",func(t *testing.T) {
		rows:=append(slices.Clone(f.good),row{key:countKey("external import endpoints"),value:encodeCount(2)},row{key:countKey("go dataflow source endpoints"),value:encodeCount(3)})
		got,err:=w3K3ProjectionCheck(f.seal(t,rows))
		require.NoError(t,err)
		require.Equal(t,3,got.Carried)
		for _,key:=range [][]byte{countKey("revisions","tail"),countKey("external import endpoints","tail"),countKey("go dataflow source endpoints","tail"),countKey("unknown"),countKey("off incoming owner","id","repo")} {
			bad:=append(slices.Clone(rows),row{key:key,value:encodeCount(1)})
			w3K3ProjectionRequireStop(t,f.seal(t,bad),"unexpected ordinary or foreign C")
		}
	})
	t.Run("stale-seals-or-foreign-stage",func(t *testing.T) {
		spec:=f.seal(t,f.good)
		for _, change:=range []func(*w3K3ProjectionSpec){
			func(s *w3K3ProjectionSpec){s.Physical.SHA=strings.Repeat("0",64)},
			func(s *w3K3ProjectionSpec){s.Private.SHA=strings.Repeat("0",64)},
			func(s *w3K3ProjectionSpec){s.Logical.SHA=strings.Repeat("0",64)},
			func(s *w3K3ProjectionSpec){s.Witness.SHA=strings.Repeat("0",64)},
			func(s *w3K3ProjectionSpec){batch:=*s.Batch; batch.SHA=strings.Repeat("0",64); s.Batch=&batch},
		} {
			stale:=spec
			change(&stale)
			w3K3ProjectionRequireStop(t,stale,"digest")
		}
		alias:=spec
		alias.Spill=1
		w3K3ProjectionRequireStop(t,alias,"foreign arm, spill, or cut")
		alias=spec
		alias.Batch=nil
		w3K3ProjectionRequireStop(t,alias,"missing or foreign qualified terminal prewrite ledger")
		wrongStage:=f
		wrongStage.stage.Stage=StageDerived
		w3K3ProjectionRequireStop(t,wrongStage.seal(t,f.good),"missing or foreign supported built stage witness")
	})
	t.Run("logical-receipt-not-a-fallback", func(t *testing.T) {
		spec := f.seal(t, f.good)
		raw, err := os.ReadFile(spec.Logical.Path)
		require.NoError(t, err)
		altered := bytes.Replace(raw, []byte(`"name":"file"`), []byte(`"name":"fake"`), 1)
		require.NotEqual(t, raw, altered)
		spec.Logical = w3K3ProjectionFixtureInput(t, filepath.Dir(spec.Logical.Path), filepath.Base(spec.Logical.Path), altered)
		w3K3ProjectionRequireStop(t, spec, "changed logical N body")
	})
	t.Run("unsupported-prewrite-tag",func(t *testing.T) {
		spec:=f.seal(t,f.good)
		raw,err:=os.ReadFile(spec.Batch.Path)
		require.NoError(t,err)
		changed:=bytes.Replace(raw,[]byte(`"int64"`),[]byte(`"opaque"`),1)
		file:=w3K3ProjectionFixtureInput(t,filepath.Dir(spec.Batch.Path),filepath.Base(spec.Batch.Path),changed)
		spec.Batch=&file
		w3K3ProjectionRequireStop(t,spec,"unsupported or inexact terminal metadata tag")
	})
}

// Wrong but resealed logical witness inputs must fail at the held coverage
// predicate before encoding an impossible duplicate/unsorted wire witness.
func w3K3HeldCoverageFixtureCases() map[string]*RelationCoverage {
	return map[string]*RelationCoverage{
		"missing": {IsolationChecked:true, DeferredLanguages:[]string{"gitignore", "json"}},
		"empty": {IsolationChecked:true},
		"extra": {IsolationChecked:true, DeferredLanguages:[]string{"gitignore", "json", "python", "yaml"}},
		"duplicate": {IsolationChecked:true, DeferredLanguages:[]string{"gitignore", "json", "json", "yaml"}},
		"unsorted": {IsolationChecked:true, DeferredLanguages:[]string{"json", "gitignore", "yaml"}},
		"unchecked": {DeferredLanguages:[]string{"gitignore", "json", "yaml"}},
		"dependency": {IsolationChecked:true, DeferredLanguages:[]string{"gitignore", "json", "yaml"}, IsolationDependencies:[]RebuildIsolationDependency{{SupportedLanguage:"go", DeferredLanguage:"yaml"}}},
		"absent": nil,
	}
}

func w3K3HeldCoverageFixtureWitness(t *testing.T, old w3K3EdgeInput, coverage *RelationCoverage) w3K3EdgeInput {
	t.Helper()
	raw, err := os.ReadFile(old.Path)
	require.NoError(t, err)
	var w Witness
	require.NoError(t,json.Unmarshal(raw,&w))
	w.Relations=coverage
	body, err := json.Marshal(w)
	require.NoError(t,err)
	return w3K3ProjectionFixtureInput(t,filepath.Dir(old.Path),filepath.Base(old.Path),append(body, '\n'))
}

func TestW3K3ServingProjectionHeldWitness(t *testing.T) {
	for _, arm := range []string{"PRODUCT", "PRODUCT-1"} {
		for _, cut := range []string{"published-relations", "publication"} {
			f := w3K3ProjectionBuildFixture(t,arm,cut,false)
			for name, coverage := range w3K3HeldCoverageFixtureCases() {
				t.Run(arm+"/"+cut+"/"+name,func(t *testing.T){
					s := f.seal(t,f.good)
					s.Witness=w3K3HeldCoverageFixtureWitness(t,s.Witness,coverage)
					w3K3ProjectionRequireStop(t,s,"missing or foreign supported built stage witness")
				})
			}
		}
	}
}
