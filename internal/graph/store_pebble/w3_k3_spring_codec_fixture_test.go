// Synthetic C3 controls. Temporary transport files only; no ambient producer.
package store_pebble

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// Given complete private and named serving cuts, When unrelated YAML (or a
// built-empty overlay) cannot nominate Spring rows, Then ordinary prewrite
// and retained ordinary Calls close, with no full serving credit.
func TestW3K3SpringCodec(t *testing.T) {
	for _, arm := range []string{"PRODUCT", "PRODUCT-1"} {
		for _, builtEmpty := range []bool{false, true} {
			name := arm + "/unrelated-yaml"
			if builtEmpty {
				name = arm + "/built-empty-overlay"
			}
			t.Run(name, func(t *testing.T) {
				f := w3K3SpringBaseFixture(builtEmpty)
				s := f.write(t, arm)
				got, err := w3K3SpringCheck(s)
				require.NoError(t, err)
				require.True(t, got.FixtureOnly)
				require.False(t, got.ServingCredit)
				require.Equal(t, "spring-absence-codec-only", got.Status)
				require.Equal(t, [3]int{1, 1, 1}, got.Ordinary)
				require.Equal(t, map[string]int{"config_key":0, "reads_config":0, "spring.Bean":0}, got.Roles)
				require.Equal(t, len(f.origins), got.Origins)
				require.Equal(t, 1, got.Artifacts)
				if builtEmpty {
					require.Equal(t, [2]int{1, 2}, got.CheckedNodes)
					require.Zero(t, got.CheckedUndo)
					require.Zero(t, got.Projected)
				} else {
					require.Equal(t, [2]int{2, 4}, got.CheckedNodes)
					require.Equal(t, [2]int{1, 0}, got.CheckedEdges)
					require.Equal(t, 2, got.CheckedUndo)
					require.Equal(t, 1, got.Projected)
				}
				require.Equal(t, 1, got.Calls)
			})
		}
	}
}

type w3K3SpringFixture struct {
	main, pre, relations, contracts, terminal []*graph.Node
	privateEdge *graph.Edge
	calls [3]*graph.Edge
	origins map[string]w3K3SpringOrigin
	early map[string]string
	old map[string]*graph.Node
	undoFault string
	stageWitnessFault bool
	missingBeforeRestoreSource string
	rootDigestFault string
	batch [][]any
}

func w3K3SpringFileFact(n *graph.Node, status, extractor string) w3K3SpringOrigin {
	return w3K3SpringOrigin{Status:status, Extractor:extractor, File:&w3K3SpringFile{
		ID:n.ID, FilePath:n.FilePath, Language:n.Language, w3K3SpringScope:w3K3SpringScope{n.RepoPrefix,n.WorkspaceID},
	}}
}

func w3K3SpringBaseFixture(builtEmpty bool) w3K3SpringFixture {
	contract := &graph.Node{ID:"contract::ordinary", Name:"ordinary", Kind:graph.KindContract, FilePath:"main.go", Language:"contract"}
	owner := &graph.Node{ID:"reader", Name:"reader", Kind:graph.KindType, FilePath:"main.go", Language:"go", Meta:map[string]any{"spring_config_keys":[]any{""}}}
	call := &graph.Edge{From:owner.ID, To:"target", Kind:graph.EdgeCalls, FilePath:"main.go", Line:2, Meta:map[string]any{"via":"ordinary", "number":int64(7)}}
	provider := &graph.Edge{From:owner.ID, To:contract.ID, Kind:graph.EdgeProvides, FilePath:"main.go", Line:1}
	f := w3K3SpringFixture{
		main:[]*graph.Node{owner},
		pre:[]*graph.Node{owner, {ID:"go.mod", Name:"go.mod", Kind:graph.KindFile, FilePath:"go.mod", Language:"go"}},
		relations:[]*graph.Node{owner, {ID:"target", Name:"target", Kind:graph.KindFunction, FilePath:"main.go", Language:"go"}},
		calls:[3]*graph.Edge{call,call,call}, early:map[string]string{}, old:map[string]*graph.Node{},
		origins:map[string]w3K3SpringOrigin{"go.mod":{Status:"nonparse"}},
		batch:[][]any{
			w3K3SpringFixtureN(contract), w3K3SpringFixtureE(provider, nil),
			{"shape", owner.ID, &contracts.Shape{Kind:"struct", Fields:[]contracts.ShapeField{{Name:"value",Type:"string"}}}},
		},
	}
	for path, extractor := range w3K3SpringSupport {
		n := &graph.Node{ID:path, Kind:graph.KindFile, FilePath:path, Language:extractor}
		f.origins[path] = w3K3SpringFileFact(n,"parsed-held",extractor)
	}
	f.contracts = append(slices.Clone(f.relations), contract)
	f.terminal = slices.Clone(f.contracts)
	if builtEmpty {
		owner.Meta["spring_config_keys"] = []string{"eligible-without-projection"}
	}
	if !builtEmpty {
		f.setFile("config/runtime.YaML", "go", false)
		f.privateEdge = call
		f.early[owner.ID], f.old[owner.ID] = owner.FilePath, owner
		f.early["only-overlay"] = owner.FilePath
		f.pre[0] = &graph.Node{ID:owner.ID, Name:owner.ID, Kind:graph.KindContract, FilePath:owner.FilePath, Language:"contract"}
		f.pre = append(f.pre, &graph.Node{ID:"only-overlay", Name:"only-overlay", Kind:graph.KindContract, FilePath:owner.FilePath, Language:"contract"})
	}
	return f
}

func (f *w3K3SpringFixture) setFile(path, language string, skipped bool) {
	old := "config/runtime.YaML"
	for _, cut := range []*[]*graph.Node{&f.main,&f.pre} {
		*cut = slices.DeleteFunc(*cut, func(n *graph.Node) bool { return n.ID == old })
	}
	delete(f.origins, old)
	n := &graph.Node{ID:path, Name:path, Kind:graph.KindFile, FilePath:path, Language:language}
	status, extractor := "parsed-live", "go"
	if skipped {
		n.FilePath = "" // pinned producer falls back to ID
		n.Meta = map[string]any{"size_skipped":true}
		status, extractor = "skip-live", ""
	}
	f.main = append(f.main,n)
	f.pre = append(f.pre,n)
	f.origins[path] = w3K3SpringFileFact(n,status,extractor)
}

func (f *w3K3SpringFixture) addReader(key any, workspace string) {
	before := &graph.Node{ID:"eligible", Name:"eligible", Kind:graph.KindField, FilePath:"main.go", Language:"go", WorkspaceID:workspace, Meta:map[string]any{"spring_config_keys":key}}
	after := *before
	after.Meta = map[string]any{"spring_config_keys":key,"is_test":true,"test_role":"test"}
	f.main = append(f.main,before)
	f.pre = append(f.pre,&after)
}

func w3K3SpringFixtureN(n *graph.Node) []any {
	return []any{"N",n.ID,map[string]any{"node":n,"meta_types":[]any{"map[string]interface {}",true,map[string]any{}}}}
}

func w3K3SpringFixtureE(e *graph.Edge, via []any) []any {
	m := map[string]any{}
	if via != nil {
		m["via"] = via
	}
	return []any{"E",w3K3EdgeLogicalKey(e),map[string]any{"edge":w3K3SpringEdgeJSON(e),"meta_types":[]any{"map[string]interface {}",via==nil,m}}}
}

func w3K3SpringEdgeJSON(e *graph.Edge) json.RawMessage {
	body, err := w3K3ProjectionEdgeBody(e)
	if err != nil {
		panic(err)
	}
	return body
}

func w3K3SpringFixtureCut(t *testing.T, dir, name string, stage Stage, q w3K3SpringQualified, nodes []*graph.Node, e *graph.Edge, fixture *w3K3SpringFixture) w3K3SpringCut {
	t.Helper()
	var logical bytes.Buffer
	enc := json.NewEncoder(&logical)
	var rows []row
	for _, n := range nodes {
		raw, err := encodeNodeRecord(n, appendContractRowMetadata)
		if stage == 0 || n.Kind != graph.KindContract {
			raw, err = encodeNode(n)
		}
		require.NoError(t, err)
		key := pendingNodeKey(n.ID)
		rows = append(rows,row{key:key,value:raw})
		require.NoError(t, enc.Encode([]any{"N",n.ID,n}))
		if _, needed := fixture.early[n.ID]; name != "pre-framework-1" || !needed {
			continue
		}
		if n.ID == "reader" && fixture.undoFault == "missing" {
			continue
		}
		live := sha256.Sum256(append([]byte{1},raw...))
		u := append([]byte(nil),live[:]...)
		if old := fixture.old[n.ID]; old != nil {
			copy := *old
			if n.ID == "reader" {
				switch fixture.undoFault {
				case "unbound": copy.ID += "-foreign"
				case "wrong-value": copy.Meta = nil
				case "bad-live": u[0] ^= 1
				}
			}
			saved, err := encodeNode(&copy)
			require.NoError(t, err)
			u = append(append(u,1),saved...)
			if n.ID == "reader" && fixture.undoFault == "old-absent" {
				u = u[:32]
			}
		}
		rows = append(rows,row{key:append(bytes.Clone(rebuildContractUndoPrefix),key...),value:u})
	}
	if e != nil {
		key := pendingEdgeKey(e)
		raw, err := encodeEdgeRecord(e, appendContractRowMetadata)
		require.NoError(t, err)
		if stage != 0 {
			key = outEdgeKey(e,edgeIdentity(e))
		}
		rows = append(rows,row{key:key,value:raw})
		require.NoError(t, enc.Encode([]any{"E",w3K3EdgeLogicalKey(e),w3K3SpringEdgeJSON(e)}))
	}
	var witness *w3K3EdgeInput
	if stage != 0 {
		slices.SortFunc(rows,func(a,b row) int { return bytes.Compare(a.key,b.key) })
		h := goldWitness{digest:blake3.New()}
		for _, r := range rows { h.add(r) }
		h.flush()
		w := Witness{Input:q.Input,Recipe:q.Recipe,FrozenInputs:q.Frozen,Profile:FullProfile,Stage:stage,
			Relations:&RelationCoverage{IsolationChecked:true, DeferredLanguages:[]string{"gitignore", "json", "yaml"}},Families:h.families}
		if stage != StageRelations { w.Contracts = &ContractCoverage{} }
		if stage == StageSearch { w.Unsupported = deferredFamilies(true) }
		// Keep the foreign input nonzero so encodeWitness succeeds before checker refusal.
		if stage == StageContracts && fixture.stageWitnessFault { w.Input[1] ^= 1 }
		raw, err := encodeWitness(w)
		require.NoError(t,err)
		rows = append(rows,row{key:publicationWitnessKey,value:raw})
		x := w3K3SpringFixtureJSON(t,dir,name+"-witness.ndjson",w)
		witness = &x
	}
	slices.SortFunc(rows,func(a,b row) int { return bytes.Compare(a.key,b.key) })
	return w3K3SpringCut{
		Logical:w3K3ProjectionFixtureInput(t,dir,name+".ndjson",logical.Bytes()),
		Physical:w3K3ProjectionFixturePhysical(t,dir,name+"-physical.ndjson.gz",rows),
		Witness:witness,
	}
}

func w3K3SpringFixtureJSON(t *testing.T, dir,name string, values ...any) w3K3EdgeInput {
	t.Helper()
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	for _, value := range values { require.NoError(t,enc.Encode(value)) }
	return w3K3ProjectionFixtureInput(t,dir,name,raw.Bytes())
}

func (f *w3K3SpringFixture) write(t *testing.T, arm string) w3K3SpringSpec {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t,err)
	dir := filepath.Join(root,arm)
	require.NoError(t,os.Mkdir(dir,0700))
	spill := 1<<20
	if arm=="PRODUCT-1" { spill=1 }
	epoch := w3K3SpringEpoch{arm,spill,w3K3SpringProduct,w3K3SpringTree,w3K3SpringManifest,strings.Repeat("a",64)}
	var frozen bytes.Buffer
	z := gzip.NewWriter(&frozen)
	enc := json.NewEncoder(z)
	rootBytes := []byte(w3K3SpringRootContent)
	digest, err := w3K3SpringRootDigest(rootBytes)
	require.NoError(t,err)
	switch f.rootDigestFault {
	case "sha256":
		digest = sha256.Sum256(rootBytes)
	case "foreign-blake3":
		digest = blake3.Sum256(append(bytes.Clone(rootBytes), 'x'))
	}
	require.NoError(t,enc.Encode(map[string]any{"kind":18,"path":[]byte("go.mod"),"present":true,"digest":digest,"module":map[string]any{}}))
	for _, path := range []string{"package.json","package-lock.json","yarn.lock","pnpm-lock.yaml"} {
		require.NoError(t,enc.Encode(map[string]any{"kind":18,"path":[]byte(path)}))
	}
	require.NoError(t,z.Close())
	s := w3K3SpringSpec{w3K3SpringEpoch:epoch,Frozen:w3K3ProjectionFixtureInput(t,dir,"frozen-inputs.ndjson.gz",frozen.Bytes())}
	byPath, origins, counts := map[string]string{}, map[string]string{}, map[string]int{}
	for path,fact := range f.origins {
		if fact.Status != "nonparse" { origins[path] = path }
		if fact.Extractor != "" { byPath[path] = fact.Extractor; counts[fact.Extractor]++ }
	}
	s.Census = w3K3SpringFixtureJSON(t,dir,"census.ndjson",map[string]any{"admitted":len(byPath),"by_id":counts,"by_path":byPath,"origins":origins})
	q := w3K3SpringQualified{w3K3SpringEpoch:epoch,Input:HeadDigest{1},Recipe:HeadDigest{2},Frozen:HeadDigest{3},Origins:f.origins,
		Sources:map[string]string{"census.ndjson":s.Census.SHA,"frozen-inputs.ndjson.gz":s.Frozen.SHA}}
	s.ProductInput = w3K3SpringFixtureJSON(t,dir,"product-input.ndjson", map[string]any{
		"corpus":"gortex", "scope":"supported", "commit":w3K3SpringSource, "manifest_sha256":epoch.Manifest, "admitted":len(byPath),
		"request":map[string]any{"ProvidersOff":true,"Witness":Witness{Input:q.Input, Recipe:q.Recipe, FrozenInputs:q.Frozen, Profile:FullProfile, Stage:StageManifest}},
	})
	s.StageResults = w3K3SpringFixtureJSON(t,dir,"stage-results.ndjson",map[string]any{"stage":"capture","spill_threshold":spill,"value":true})
	stages := CoreStages()
	s.Complete = w3K3SpringFixtureJSON(t,dir,"product-complete.ndjson",map[string]any{"complete":true,"owner_elapsed_ns":1,"stages":stages[:]})
	q.Sources["product-input.ndjson"], q.Sources["stage-results.ndjson"], q.Sources["product-complete.ndjson"] = s.ProductInput.SHA, s.StageResults.SHA, s.Complete.SHA
	for _, name := range []string{"owner-inputs.ndjson", "parse-receipts.ndjson", "raw-admission-physical.ndjson.gz", "post-isolation-physical.ndjson.gz",
		"before-restore-held.ndjson.gz", "before-restore-holdout-scopes.ndjson", "post-restore-physical.ndjson.gz", "holdout-restored.ndjson.gz"} { q.Sources[name]=strings.Repeat("b",64) }
	if f.missingBeforeRestoreSource != "" {
		delete(q.Sources,f.missingBeforeRestoreSource)
		// The obsolete nonexistent name never substitutes for either real stream.
		q.Sources["before-restore-physical.ndjson.gz"]=strings.Repeat("b",64)
	}
	s.Qualified = w3K3SpringFixtureJSON(t,dir,"qualified-spring-cohort.ndjson",q)
	s.EarlyIDs = w3K3SpringFixtureJSON(t,dir,"early-contract-ids.ndjson",
		map[string]any{"cut":"before-clones","ids":f.early},map[string]any{"cut":"pre-framework-1","ids":f.early})
	batch := make([]any,len(f.batch))
	for i := range f.batch { batch[i] = f.batch[i] }
	s.Batch = w3K3SpringFixtureJSON(t,dir,"contract-batches.ndjson",batch...)
	s.AfterMain = w3K3SpringFixtureCut(t,dir,"after-main",0,q,f.main,f.privateEdge,f)
	s.PreFramework = w3K3SpringFixtureCut(t,dir,"pre-framework-1",0,q,f.pre,nil,f)
	s.Relations = w3K3SpringFixtureCut(t,dir,"published-relations",StageRelations,q,f.relations,f.calls[0],f)
	s.Contracts = w3K3SpringFixtureCut(t,dir,"published-contracts",StageContracts,q,f.contracts,f.calls[1],f)
	s.Publication = w3K3SpringFixtureCut(t,dir,"publication",StageSearch,q,f.terminal,f.calls[2],f)
	return s
}

// Given a valid independently resealed arm (unless transport is the fault),
// When one deciding input or carried value changes, Then the same entrypoint
// refuses it, even when the other arm has the identical fault.
func TestW3K3SpringCodecRejects(t *testing.T) {
	cases := []struct {
		name, want string
		change func(*w3K3SpringFixture)
	}{
		{"prewrite-config-key", "forbidden prewrite N role", func(f *w3K3SpringFixture) {
			f.batch = append(f.batch,w3K3SpringFixtureN(&graph.Node{ID:"cfg::spring::x", Kind:graph.KindConfigKey, Name:"x", Language:"yaml"}))
		}},
		{"prewrite-reads-config", "forbidden prewrite E role", func(f *w3K3SpringFixture) {
			f.batch = append(f.batch,w3K3SpringFixtureE(&graph.Edge{From:"reader",To:"cfg::spring::x",Kind:graph.EdgeReadsConfig},nil))
		}},
		{"prewrite-bean-hits-ordinary-incumbent", "forbidden prewrite E role spring.Bean", func(f *w3K3SpringFixture) {
			proposal := *f.calls[0]
			proposal.Meta = map[string]any{"via":"spring.Bean"}
			f.batch = append(f.batch,w3K3SpringFixtureE(&proposal,[]any{"string","spring.Bean"}))
		}},
		{"prewrite-non-bean-call", "invalid prewrite Call role", func(f *w3K3SpringFixture) {
			proposal := *f.calls[0]
			proposal.Meta = map[string]any{"via":"ordinary"}
			f.batch = append(f.batch,w3K3SpringFixtureE(&proposal,[]any{"string","ordinary"}))
		}},
		{"prewrite-forged-key", "invalid prewrite E identity", func(f *w3K3SpringFixture) {
			f.batch[1][1] = w3K3EdgeLogicalKey(f.calls[0])
		}},
		{"prewrite-type-forgery", "typed prewrite E disagrees", func(f *w3K3SpringFixture) {
			proposal := *f.calls[0]
			proposal.Kind = graph.EdgeProvides
			proposal.Meta = map[string]any{"via":"spring.Bean"}
			f.batch = append(f.batch,w3K3SpringFixtureE(&proposal,[]any{"string","ordinary"}))
		}},
		{"prewrite-unknown-family", "forbidden prewrite family", func(f *w3K3SpringFixture) {
			f.batch = append(f.batch,[]any{"T","reader",nil})
		}},
		{"prewrite-omission", "forbidden prewrite family", func(f *w3K3SpringFixture) {
			f.batch = append(f.batch,[]any{"omission",[]any{"","main.go","spring","reader","x"},nil})
		}},
		{"prewrite-duplicate", "duplicate prewrite identity", func(f *w3K3SpringFixture) {
			f.batch = append(f.batch,f.batch[1])
		}},
		{"prewrite-empty", "missing ordinary prewrite witness", func(f *w3K3SpringFixture) { f.batch=nil }},
		{"or-profile-non-java-file", "qualifying Spring application profile", func(f *w3K3SpringFixture) { f.setFile("config/application-prod.yaml","go",false) }},
		{"uppercase-extension-projects-but-profile-is-literal", "scoped Spring config reader", func(f *w3K3SpringFixture) {
			f.setFile("application-prod.YAML","go",false)
			f.addReader([]string{""},"") // []any{""} would not qualify
		}},
		{"case-folded-java-language-only-projection", "scoped Spring config reader", func(f *w3K3SpringFixture) {
			f.setFile("ordinary.txt","JAva",false)
			f.addReader([]string{"x"},"")
		}},
		{"skipped-profile-id-fallback", "qualifying Spring application profile", func(f *w3K3SpringFixture) { f.setFile("application-prod.yaml","yaml",true) }},
		{"stamped-eligible-reader", "scoped Spring config reader", func(f *w3K3SpringFixture) { f.addReader([]any{"service.port"},"") }},
		{"java-method-repo-not-workspace", "scoped Java Method", func(f *w3K3SpringFixture) {
			n := &graph.Node{ID:"java-method", Kind:graph.KindMethod, Language:"java", WorkspaceID:"other"}
			f.main,f.pre = append(f.main,n),append(f.pre,n)
		}},
		{"missing-journal", "journal inventory", func(f *w3K3SpringFixture) { f.undoFault="missing" }},
		{"unbound-old-n", "unbound old N", func(f *w3K3SpringFixture) { f.undoFault="unbound" }},
		{"wrong-old-n-wire", "old N overlay value differs", func(f *w3K3SpringFixture) { f.undoFault="wrong-value" }},
		{"false-old-absence", "old N overlay value differs", func(f *w3K3SpringFixture) { f.undoFault="old-absent" }},
		{"bad-live-hash", "unbound live N overlay journal", func(f *w3K3SpringFixture) { f.undoFault="bad-live" }},
		{"unsupported-manifest-addition", "unsupported producer node addition", func(f *w3K3SpringFixture) {
			f.pre=append(f.pre,&graph.Node{ID:"package.json",Name:"package.json",FilePath:"package.json",Kind:graph.KindFile,Language:"json"})
		}},
		{"manifest-primary-mismatch", "unbound manifest artifact primary", func(f *w3K3SpringFixture) { f.pre[1].Language="json" }},
		{"missing-support", "missing or foreign named support input", func(f *w3K3SpringFixture) { delete(f.origins,".gitignore") }},
		{"unsupported-producer-reader-transition", "unexplained producer node transition", func(f *w3K3SpringFixture) {
			f.addReader([]any{""},"")
			f.pre[len(f.pre)-1].Meta["spring_config_keys"] = []string{""}
		}},
		{"serving-same-json-different-wire", "ordinary Call typed stage delta at contracts", func(f *w3K3SpringFixture) {
			e := *f.calls[0]
			e.Meta=map[string]any{"via":"ordinary","number":float64(7)}
			f.calls[1]=&e
		}},
		{"serving-ordinary-removal", "ordinary Call typed stage delta at contracts", func(f *w3K3SpringFixture) { f.calls[1]=nil }},
		{"serving-later-bean", "forbidden serving role calls at search", func(f *w3K3SpringFixture) {
			e := *f.calls[0]
			e.Meta=map[string]any{"via":"spring.Bean"}
			f.calls[2]=&e
		}},
		{"serving-contracts-reads-config", "forbidden serving role reads_config at contracts", func(f *w3K3SpringFixture) {
			e := *f.calls[0]
			e.Kind=graph.EdgeReadsConfig
			f.calls[1]=&e
		}},
		{"unchanged-forbidden-incumbent", "forbidden serving role config_key at relations", func(f *w3K3SpringFixture) {
			n := &graph.Node{ID:"cfg::spring::x",Kind:graph.KindConfigKey,Name:"x",Language:"yaml"}
			f.relations=append(f.relations,n)
			f.contracts=append(f.contracts,n)
			f.terminal=append(f.terminal,n)
		}},
		{"missing-before-restore-held", "unqualified producer evidence before-restore-held.ndjson.gz", func(f *w3K3SpringFixture) { f.missingBeforeRestoreSource="before-restore-held.ndjson.gz" }},
		{"missing-before-restore-scopes", "unqualified producer evidence before-restore-holdout-scopes.ndjson", func(f *w3K3SpringFixture) { f.missingBeforeRestoreSource="before-restore-holdout-scopes.ndjson" }},
		{"sha256-as-frozen-root", "unbound frozen go.mod content", func(f *w3K3SpringFixture) { f.rootDigestFault="sha256" }},
		{"foreign-blake3-frozen-root", "unbound frozen go.mod content", func(f *w3K3SpringFixture) { f.rootDigestFault="foreign-blake3" }},
		{"foreign-witness-epoch", "foreign supported built witness", func(f *w3K3SpringFixture) { f.stageWitnessFault=true }},
	}
	for _, tc := range cases {
		t.Run(tc.name,func(t *testing.T) {
			for _, arm := range []string{"PRODUCT","PRODUCT-1"} {
				t.Run(arm,func(t *testing.T) {
					f := w3K3SpringBaseFixture(false)
					tc.change(&f)
					s := f.write(t,arm)
					got,err := w3K3SpringCheck(s)
					require.ErrorContains(t,err,tc.want)
					require.Equal(t,w3K3SpringResult{},got)
				})
			}
		})
	}
}

func TestW3K3SpringCodecDescriptors(t *testing.T) {
	t.Run("independent-root-sha256-mismatch",func(t *testing.T){
		_, err := w3K3SpringRootDigest(append([]byte(w3K3SpringRootContent), 'x'))
		require.ErrorContains(t,err,"unbound D26 go.mod SHA-256")
	})
	f := w3K3SpringBaseFixture(false)
	base := f.write(t,"PRODUCT")
	other := f.write(t,"PRODUCT-1")
	for _, tc := range []struct{
		name,want string
		change func(*w3K3SpringSpec)
	}{
		{"wrong-arm","foreign same-arm cut descriptor",func(s *w3K3SpringSpec){ s.Contracts=other.Contracts }},
		{"wrong-cut","foreign same-arm cut descriptor",func(s *w3K3SpringSpec){ s.PreFramework = s.AfterMain }},
		{"wrong-spill","foreign Spring arm, spill or pin",func(s *w3K3SpringSpec){ s.Spill=1 }},
		{"wrong-product-pin","foreign Spring arm, spill or pin",func(s *w3K3SpringSpec){ s.Product="wrong" }},
		{"stale-content-digest","sealed input digest",func(s *w3K3SpringSpec){ s.Batch.SHA=strings.Repeat("c",64) }},
		{"stale-qualified-epoch","foreign producer cohort",func(s *w3K3SpringSpec){ s.Seal=strings.Repeat("c",64) }},
	} {
		t.Run(tc.name,func(t *testing.T){
			s := base
			tc.change(&s)
			got,err := w3K3SpringCheck(s)
			require.ErrorContains(t,err,tc.want)
			require.Equal(t,w3K3SpringResult{},got)
		})
	}
}

func TestW3K3SpringCodecHeldWitness(t *testing.T) {
	for _, arm := range []string{"PRODUCT", "PRODUCT-1"} {
		for _, stage := range []string{"Relations", "Contracts", "Search"} {
			for name, coverage := range w3K3HeldCoverageFixtureCases() {
				t.Run(arm+"/"+stage+"/"+name,func(t *testing.T){
					f := w3K3SpringBaseFixture(false)
					s := f.write(t,arm)
					cut := &s.Relations
					switch stage {
					case "Contracts": cut=&s.Contracts
					case "Search": cut=&s.Publication
					}
					bad := w3K3HeldCoverageFixtureWitness(t,*cut.Witness,coverage)
					cut.Witness=&bad
					got,err := w3K3SpringCheck(s)
					require.ErrorContains(t,err,"foreign supported built witness")
					require.Equal(t,w3K3SpringResult{},got)
				})
			}
		}
	}
}
