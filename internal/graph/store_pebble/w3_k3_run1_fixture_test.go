// Synthetic only: generate the tiny same-seal fixture via pinned Product codecs.
package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
)

var w3Run1FixtureRequest = flag.String("w3-run1-fixture-spec", "", "synthetic fixture graph request")
var w3Run1FixtureScope = flag.String("w3-run1-fixture-scope", "", "synthetic receipt scope")

type w3Run1Graph struct {
	nodes []*graph.Node
	edges []*graph.Edge
}

func w3Run1Decode(t *testing.T, rows []json.RawMessage) w3Run1Graph {
	t.Helper()
	var out w3Run1Graph
	for _, line := range rows {
		var triple []json.RawMessage
		require.NoError(t, json.Unmarshal(line, &triple))
		require.Len(t, triple, 3)
		var tag string
		require.NoError(t, json.Unmarshal(triple[0], &tag))
		switch tag {
		case "N":
			var n graph.Node
			require.NoError(t, json.Unmarshal(triple[2], &n))
			// Exactly the tiny fixture contract type tree in build_fixture.py.
			if n.Meta != nil && n.Kind == graph.KindContract && n.Meta["line"] != nil {
				n.Meta["line"] = int(3)
				n.Meta["confidence"] = int(1)
			}
			out.nodes = append(out.nodes, &n)
		case "E":
			var e struct {
				graph.Edge
				Bits uint64 `json:"confidence_bits"`
			}
			require.NoError(t, json.Unmarshal(triple[2], &e))
			e.Edge.Confidence = math.Float64frombits(e.Bits)
			out.edges = append(out.edges, &e.Edge)
		default:
			t.Fatalf("unknown fixture family %q", tag)
		}
	}
	return out
}

func w3Run1GraphOf(groups ...w3Run1Graph) w3Run1Graph {
	var out w3Run1Graph
	for _, group := range groups {
		out.nodes = append(out.nodes, group.nodes...)
		out.edges = append(out.edges, group.edges...)
	}
	return out
}

func (g w3Run1Graph) pending(t *testing.T) []row {
	t.Helper()
	var out []row
	for _, n := range g.nodes {
		value, err := encodeNode(n)
		require.NoError(t, err)
		out = append(out, row{key: pendingNodeKey(n.ID), value:value})
	}
	for _, e := range g.edges {
		value, err := encodeEdge(e)
		require.NoError(t, err)
		out = append(out, row{key: pendingEdgeKey(e), value:value})
	}
	return out
}

func (g w3Run1Graph) logical(t *testing.T, dir, cut string) {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	nodes, edges := slices.Clone(g.nodes), slices.Clone(g.edges)
	slices.SortFunc(nodes, func(a,b *graph.Node) int { return bytes.Compare(pendingNodeKey(a.ID),pendingNodeKey(b.ID)) })
	slices.SortFunc(edges, func(a,b *graph.Edge) int { return bytes.Compare(pendingEdgeKey(a),pendingEdgeKey(b)) })
	for _, n := range nodes { require.NoError(t, enc.Encode([]any{"N", n.ID, n})) }
	for _, e := range edges {
		body, err := w3K3ProjectionEdgeBody(e)
		require.NoError(t, err)
		require.NoError(t, enc.Encode([]any{"E", w3K3EdgeLogicalKey(e), json.RawMessage(body)}))
	}
	w3K3ProjectionFixtureInput(t, dir, cut+".ndjson", buf.Bytes())
}

func w3Run1DiskRows(t *testing.T, dir, cut string, rows []row) {
	t.Helper()
	slices.SortFunc(rows, func(a,b row) int { return bytes.Compare(a.key,b.key) })
	for i := 1; i < len(rows); i++ { require.Less(t,bytes.Compare(rows[i-1].key,rows[i].key),0) }
	w3K3ProjectionFixturePhysical(t,dir,cut+"-physical.ndjson.gz",rows)
}

func w3Run1HeldMarkers(t *testing.T, held w3Run1Graph) []row {
	t.Helper()
	var rows []row
	for _, n := range held.nodes {
		raw, err := encodeNode(n)
		require.NoError(t,err)
		rows = append(rows,row{key:append([]byte("g!n"),pendingNodeKey(n.ID)...),value:append(appendMetaString(nil,n.FilePath),raw...)})
	}
	for _, e := range held.edges {
		rows = append(rows,row{key:append([]byte("g!e"),pendingEdgeKey(e)...),value:[]byte(e.FilePath)})
	}
	return rows
}

func w3Run1OverlayJournal(t *testing.T, old, live *graph.Node) []row {
	t.Helper()
	raw, err := encodeNode(live)
	require.NoError(t,err)
	before, err := encodeNode(old)
	require.NoError(t,err)
	id := live.ID
	name := binary.BigEndian.AppendUint64([]byte(id),uint64(len(raw)))
	rows := []row{
		{key:pendingNodeKey(id),value:raw},
		{key:keyStrings([]byte("F"),live.FilePath,id),value:[]byte(id)},
		{key:keyStrings([]byte("R"),"",id),value:[]byte(id)},
		{key:keyStrings([]byte("Mr"),id,"","contract",id),value:name},
	}
	var out []row
	for i, r := range rows {
		digest := sha256.Sum256(append([]byte{1},r.value...))
		value := bytes.Clone(digest[:])
		if i == 0 { value = append(append(value,1),before...) } else { out = append(out,r) }
		out = append(out,row{key:append([]byte("g~"),r.key...),value:value})
	}
	return out
}

// Write Product physical families with the existing native writer. The
// fixture does not infer expected wire bytes from the Python comparator.
func w3Run1Publication(t *testing.T, dir string, raw, restored, full w3Run1Graph) {
	t.Helper()
	work := t.TempDir()
	b, err := OpenBuild(filepath.Join(work,"head"),FullProfile)
	require.NoError(t,err)
	defer func(){ require.NoError(t,b.Close()) }()
	for _, r := range raw.pending(t) {
		require.NoError(t,b.pending.Set(r.key,r.value,pebble.NoSync))
	}
	for _, stage := range []Stage{StageManifest,StageFileGraph,StageRelations,StageContracts,StageDerived,StageSearch} {
		cut := "published-" + stage.String()
		if stage == StageSearch { cut = "publication" }
		writerStage := stage
		if stage == StageRelations {
			for _, r := range restored.pending(t) {
				require.NoError(t,b.pending.Set(r.key,r.value,pebble.NoSync))
			}
		}
		if stage == StageContracts {
			require.NoError(t,b.writeContractBatch(t.Context(),RebuildContractBatch{Nodes:full.nodes},nil))
		}
		// Derived/Search families are exercised by the Python C5 fixture;
		// ordinary physical N/E/index/count closure is the Contracts writer.
		if stage == StageDerived || stage == StageSearch { writerStage = StageContracts }
		gold := sortedRuns{dir:work,name:fmt.Sprintf("fixture-%d",stage),options:b.options,format:b.db.FormatMajorVersion().MaxTableFormat(),limit:goldBufferBytes}
		var physical []row
		var logical w3Run1Graph
		if stage != StageManifest {
			require.NoError(t,b.writeRows(t.Context(), &gold, writerStage))
			require.NoError(t,gold.merge(t.Context(),func(r row) error {
			physical = append(physical,row{key:bytes.Clone(r.key),value:bytes.Clone(r.value)})
			switch {
			case r.key[0] == familyNode:
				n, err := decodeNode(r.value)
				if err != nil { return err }; logical.nodes = append(logical.nodes,n)
			case bytes.HasPrefix(r.key,[]byte{familyEdge,edgeOut}):
				e, err := decodeEdge(r.value)
				if err != nil { return err }; logical.edges = append(logical.edges,e)
			}
			return nil
			}))
		}
		logical.logical(t,dir,cut)
		slices.SortFunc(physical,func(a,b row) int { return bytes.Compare(a.key,b.key) })
		h := goldWitness{digest:blake3.New()}
		for _, r := range physical { h.add(r) }; h.flush()
		w := Witness{Input:HeadDigest{1},Recipe:HeadDigest{2},FrozenInputs:HeadDigest{3},Profile:FullProfile,Stage:stage,Families:h.families}
		if stage == StageRelations || stage == StageContracts || stage == StageDerived || stage == StageSearch {
			w.Relations=&RelationCoverage{IsolationChecked:true,DeferredLanguages:[]string{"gitignore","json","yaml"}}
		}
		if stage == StageContracts || stage == StageDerived || stage == StageSearch { w.Contracts=&ContractCoverage{} }
		if stage == StageSearch { w.Unsupported=deferredFamilies(true) }
		wire, err := encodeWitness(w)
		require.NoError(t,err)
		physical = append(physical,row{key:publicationWitnessKey,value:wire})
		w3Run1DiskRows(t,dir,cut,physical)
		w3K3SpringFixtureJSON(t,dir,cut+"-witness.ndjson",w)
	}
}

func TestW3K3Run1FixtureWire(t *testing.T) {
	if *w3Run1FixtureRequest == "" || *w3Run1FixtureScope == "" { t.Skip("explicit synthetic fixture only") }
	require.True(t,filepath.IsAbs(*w3Run1FixtureRequest) && filepath.IsAbs(*w3Run1FixtureScope))
	body, err := os.ReadFile(*w3Run1FixtureRequest)
	require.NoError(t,err)
	require.Less(t,len(body),64<<10)
	var spec struct {
		Held, Live []json.RawMessage
		Artifact, Seed, Full, Overlay json.RawMessage
	}
	require.NoError(t,json.Unmarshal(body,&spec))
	held, live := w3Run1Decode(t,spec.Held),w3Run1Decode(t,spec.Live)
	artifact, seed := w3Run1Decode(t,[]json.RawMessage{spec.Artifact}),w3Run1Decode(t,[]json.RawMessage{spec.Seed})
	full, overlay := w3Run1Decode(t,[]json.RawMessage{spec.Full}),w3Run1Decode(t,[]json.RawMessage{spec.Overlay})
	require.Len(t,held.nodes,7); require.Len(t,held.edges,1)
	require.Len(t,live.nodes,2); require.Len(t,live.edges,2)
	for _, arm := range []string{"PRODUCT","PRODUCT-1"} {
		dir := filepath.Join(*w3Run1FixtureScope,arm)
		require.NoError(t,os.Mkdir(dir,0700))
		restored := w3Run1GraphOf(live,held,artifact,seed)
		for _, cut := range []struct{name string; graph w3Run1Graph; markers, journal bool}{
			{"raw-admission",w3Run1GraphOf(live,held),true,false},
			{"post-isolation",live,true,false},
			{"after-main",w3Run1GraphOf(live,seed),true,false},
			{"pre-framework-1",w3Run1GraphOf(live,artifact,overlay),true,true},
			{"post-frameworks",w3Run1GraphOf(live,artifact,overlay),true,true},
			{"post-restore",restored,false,false},
		} {
			cut.graph.logical(t,dir,cut.name)
			rows := cut.graph.pending(t)
			if cut.markers { rows=append(rows,w3Run1HeldMarkers(t,held)...) }
			if cut.journal { rows=append(rows,w3Run1OverlayJournal(t,seed.nodes[0],overlay.nodes[0])...) }
			w3Run1DiskRows(t,dir,cut.name,rows)
		}
		w3Run1Publication(t,dir,w3Run1GraphOf(live,held),restored,full)
	}
}
