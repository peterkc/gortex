package indexer

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

// This is the cold, direct *graph.Graph lane only. Inclusion is independent
// of arm equality and of the winners actually emitted by the pass. A cap
// violation invalidates an observation; no sampling or shorter-prefix compare.
const (
	rebuildReceiverInputRows  = 100_000
	rebuildReceiverAccessRows = 150_000
	rebuildReceiverTextBytes  = 32 << 20 // independently for each retained row family
)

type rebuildReceiverMethod struct {
	ID, Receiver, Owner, Language string
}

type rebuildReceiverField struct {
	ID, Name, Receiver, Owner, Language string
	Canonical                           bool
}

// Native input identity plus provenance. The remaining row fields contain
// exactly the facts the receiver or direct capability election consumes;
// unrelated input-edge payload is not part of this projection.
type rebuildReceiverEdgeInput struct {
	Identity graph.EdgeIdentity
	Origin   string
}

func rebuildReceiverInputOf(e *graph.Edge) rebuildReceiverEdgeInput {
	return rebuildReceiverEdgeInput{Identity: graph.EdgeIdentityFor(e), Origin: e.Origin}
}

type rebuildReceiverWrite struct {
	Input                   rebuildReceiverEdgeInput
	TargetName, TargetOwner string
}

type rebuildReceiverCall struct {
	Input                      rebuildReceiverEdgeInput
	RecvField                  string
	RecvSelf                   bool
	TargetPresent              bool
	TargetKind                 graph.NodeKind
	TargetName, TargetReceiver string
	CalleeName                 string // native point-target method name or bareCallName fallback
}

type rebuildReceiverDirect struct {
	Input  rebuildReceiverEdgeInput
	Winner bool // native direct representative of this (From, To) pair
}

// Whole stored AccessesField payload, not a JSON projection (Graph's JSON
// omits Meta and Confidence). Exact float bits are included for comparison.
// After contains the actual stored winners, including native
// collapseCapabilityIdentities' smallest-via selection; never a predicted
// fixpoint or a substituted runner-up. An unchanged preexisting row does not
// prove whether the native pass re-emitted it.
type rebuildReceiverAccess struct {
	Edge           graph.Edge
	ConfidenceBits uint64
}

type rebuildReceiverBefore struct {
	Methods  []rebuildReceiverMethod
	Fields   []rebuildReceiverField
	Writes   []rebuildReceiverWrite
	Calls    []rebuildReceiverCall
	Direct   []rebuildReceiverDirect
	Accesses []rebuildReceiverAccess
}

// The caller supplies the synchronous before/after checkpoints from the same
// native arm. Compare complete typed rows from independent recorder instances
// only after Complete is true. No graph, Node/Edge pointers or graph-owned
// mutable Meta maps are retained here.
type rebuildEvidenceReceiver struct {
	Before               rebuildReceiverBefore
	After                []rebuildReceiverAccess
	BeforeSeen, Complete bool
}

func (r *rebuildEvidenceReceiver) Observe(store graph.Store, before bool) error {
	g, ok := store.(*graph.Graph)
	if !ok || g == nil {
		return fmt.Errorf("receiver evidence requires direct native Graph, got %T", store)
	}
	if before {
		if r.BeforeSeen || r.Complete {
			return fmt.Errorf("receiver evidence repeated before checkpoint")
		}
		rows, err := rebuildReceiverInputs(g)
		if err != nil {
			return err
		}
		rows.Accesses, err = rebuildReceiverAccessRowsAt(g)
		if err != nil {
			return err
		}
		r.Before = rows
		r.BeforeSeen = true
		return nil
	}
	if !r.BeforeSeen || r.Complete {
		return fmt.Errorf("receiver evidence after checkpoint out of order")
	}
	rows, err := rebuildReceiverAccessRowsAt(g)
	if err != nil {
		return err
	}
	r.After = rows
	r.Complete = true
	return nil
}

// Rows and logical variable-size data are bounded separately per retained
// family, before append. This is a logical evidence bound, not a claim about
// Go allocator RSS or Graph's native shard iterator scratch space.
type rebuildReceiverBudget struct {
	family     string
	rows, text int
}

func (b *rebuildReceiverBudget) take(text int) error {
	if b.rows <= 0 || text < 0 || text > b.text {
		return fmt.Errorf("receiver evidence %s exceeded retained row or text cap", b.family)
	}
	b.rows--
	b.text -= text
	return nil
}

func rebuildReceiverEdgeText(e *graph.Edge) int {
	return len(e.From) + len(e.To) + len(e.Kind) + len(e.FilePath) + len(e.Origin)
}

func rebuildReceiverIdentityLess(a, b graph.EdgeIdentity) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	if a.To != b.To {
		return a.To < b.To
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.FilePath != b.FilePath {
		return a.FilePath < b.FilePath
	}
	return a.Line < b.Line
}

func rebuildReceiverInputs(g *graph.Graph) (rebuildReceiverBefore, error) {
	var out rebuildReceiverBefore
	methodBudget := rebuildReceiverBudget{"methods", rebuildReceiverInputRows, rebuildReceiverTextBytes}
	fieldBudget := rebuildReceiverBudget{"fields", rebuildReceiverInputRows, rebuildReceiverTextBytes}
	writeBudget := rebuildReceiverBudget{"writes", rebuildReceiverInputRows, rebuildReceiverTextBytes}
	callBudget := rebuildReceiverBudget{"calls", rebuildReceiverInputRows, rebuildReceiverTextBytes}
	directBudget := rebuildReceiverBudget{"direct competitors", rebuildReceiverInputRows, rebuildReceiverTextBytes}

	// Native indirectMutationEdges fallback reads every language, and only
	// methods with a nonempty string receiver are eligible.
	owners := make(map[string]string)
	for n := range g.NodesByKind(graph.KindMethod) {
		receiver, _ := n.Meta["receiver"].(string)
		if receiver == "" {
			continue
		}
		owner := receiverOwnerKey(n.ID, receiver)
		if err := methodBudget.take(len(n.ID) + len(receiver) + len(owner) + len(n.Language)); err != nil {
			return rebuildReceiverBefore{}, err
		}
		out.Methods = append(out.Methods, rebuildReceiverMethod{n.ID, receiver, owner, n.Language})
		owners[n.ID] = owner
	}
	sort.Slice(out.Methods, func(i, j int) bool { return out.Methods[i].ID < out.Methods[j].ID })

	// Keep all eligible fields, including build-tag duplicates. Sort by the
	// native same-owner/name election key, then ID; the first ID wins. Never
	// substitute another candidate because its peer arm has different rows.
	for n := range g.NodesByKind(graph.KindField) {
		receiver, _ := n.Meta["receiver"].(string)
		owner := receiverOwnerKey(n.ID, receiver)
		if owner == "" || n.Name == "" {
			continue
		}
		if err := fieldBudget.take(len(n.ID) + len(n.Name) + len(receiver) + len(owner) + len(n.Language)); err != nil {
			return rebuildReceiverBefore{}, err
		}
		out.Fields = append(out.Fields, rebuildReceiverField{ID: n.ID, Name: n.Name, Receiver: receiver, Owner: owner, Language: n.Language})
	}
	sort.Slice(out.Fields, func(i, j int) bool {
		a, b := out.Fields[i], out.Fields[j]
		if a.Owner != b.Owner {
			return a.Owner < b.Owner
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.ID < b.ID
	})
	canonical := make(map[string]string)
	for i := range out.Fields {
		f := &out.Fields[i]
		if i == 0 || f.Owner != out.Fields[i-1].Owner || f.Name != out.Fields[i-1].Name {
			f.Canonical = true
			canonical[f.ID] = f.Owner
		}
	}

	// Native fixtureReplay is a direct Graph; GetNodesByIDs there is exactly
	// the same GetNode point lookup loop (excluding empty IDs), with no SQL
	// or global target map required. The seed accepts even a nameless field
	// if its receiver owner matches, unlike the field-ID election above.
	for e := range g.EdgesByKinds([]graph.EdgeKind{graph.EdgeReads, graph.EdgeWrites, graph.EdgeCalls}) {
		owner, eligible := owners[e.From]
		if !eligible {
			continue
		}
		switch e.Kind {
		case graph.EdgeWrites:
			if e.To != "" {
				if n := g.GetNode(e.To); n != nil && n.Kind == graph.KindField {
					receiver, _ := n.Meta["receiver"].(string)
					if receiverOwnerKey(n.ID, receiver) == owner {
						if err := writeBudget.take(rebuildReceiverEdgeText(e) + len(n.Name) + len(owner)); err != nil {
							return rebuildReceiverBefore{}, err
						}
						out.Writes = append(out.Writes, rebuildReceiverWrite{rebuildReceiverInputOf(e), n.Name, owner})
					}
				}
			}
			fallthrough
		case graph.EdgeReads:
			// Precisely the pairs that can compete with an indirect access:
			// eligible caller -> elected field of its own owner. Include ALL
			// direct read/write candidates for that pair, not only collisions
			// in the post-pass output. Native whole-Graph fallback uses empty
			// RepoPrefix for every direct source-order row.
			if canonical[e.To] != owner {
				continue
			}
			if err := directBudget.take(rebuildReceiverEdgeText(e)); err != nil {
				return rebuildReceiverBefore{}, err
			}
			out.Direct = append(out.Direct, rebuildReceiverDirect{Input: rebuildReceiverInputOf(e)})
		case graph.EdgeCalls:
			rf, _ := e.Meta["recv_field"].(string)
			rs, _ := e.Meta["recv_self"].(bool)
			if rf == "" && !rs {
				continue
			}
			row := rebuildReceiverCall{Input: rebuildReceiverInputOf(e), RecvField: rf, RecvSelf: rs, CalleeName: bareCallName(e.To)}
			if e.To != "" {
				if n := g.GetNode(e.To); n != nil {
					row.TargetPresent, row.TargetKind, row.TargetName = true, n.Kind, n.Name
					row.TargetReceiver, _ = n.Meta["receiver"].(string)
					if n.Kind == graph.KindMethod && n.Name != "" {
						row.CalleeName = n.Name
					}
				}
			}
			if err := callBudget.take(rebuildReceiverEdgeText(e) + len(rf) + len(row.TargetKind) + len(row.TargetName) + len(row.TargetReceiver) + len(row.CalleeName)); err != nil {
				return rebuildReceiverBefore{}, err
			}
			out.Calls = append(out.Calls, row)
		}
	}
	sort.Slice(out.Writes, func(i, j int) bool {
		return rebuildReceiverIdentityLess(out.Writes[i].Input.Identity, out.Writes[j].Input.Identity)
	})
	sort.Slice(out.Calls, func(i, j int) bool {
		a, b := out.Calls[i], out.Calls[j]
		x, y := a.Input.Identity, b.Input.Identity
		return receiverCallLess(x.From, x.FilePath, x.Line, x.To, a.RecvField, a.RecvSelf,
			y.From, y.FilePath, y.Line, y.To, b.RecvField, b.RecvSelf)
	})
	// The native direct projection sorts by repo (constant empty here), From,
	// To, Kind, FilePath, Line. The first source row per (From, To) wins.
	sort.Slice(out.Direct, func(i, j int) bool {
		return rebuildReceiverIdentityLess(out.Direct[i].Input.Identity, out.Direct[j].Input.Identity)
	})
	for i := range out.Direct {
		x := out.Direct[i].Input.Identity
		if i == 0 || x.From != out.Direct[i-1].Input.Identity.From || x.To != out.Direct[i-1].Input.Identity.To {
			out.Direct[i].Winner = true
		}
	}
	return out, nil
}

func rebuildReceiverAccessRowsAt(g *graph.Graph) ([]rebuildReceiverAccess, error) {
	budget := rebuildReceiverBudget{"accesses_field", rebuildReceiverAccessRows, rebuildReceiverTextBytes}
	var rows []rebuildReceiverAccess
	for e := range g.EdgesByKind(graph.EdgeAccessesField) {
		// Synthesis emits only string and bool metadata. A preexisting row
		// with another type is outside the proved snapshot scope, not silently
		// serialized (which would lose Go types) or dropped.
		text := rebuildReceiverEdgeText(e) + len(e.ConfidenceLabel) + len(e.Tier) + len(e.Context) + len(e.ReturnUsage) + len(e.Via) + len(e.Alias)
		for k, v := range e.Meta {
			text += len(k) + 32 // charge map entries even if all text is empty
			switch v := v.(type) {
			case string:
				text += len(v)
			case bool, nil:
			default:
				return nil, fmt.Errorf("receiver evidence unsupported accesses_field metadata type %T at %v (%q)", v, graph.EdgeIdentityFor(e), k)
			}
			if text > budget.text {
				return nil, fmt.Errorf("receiver evidence accesses_field exceeded retained text cap")
			}
		}
		if err := budget.take(text); err != nil {
			return nil, err
		}
		row := rebuildReceiverAccess{Edge: *e, ConfidenceBits: math.Float64bits(e.Confidence)}
		row.Edge.Meta = maps.Clone(e.Meta)
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		return rebuildReceiverIdentityLess(graph.EdgeIdentityFor(&rows[i].Edge), graph.EdgeIdentityFor(&rows[j].Edge))
	})
	return rows, nil
}

func TestRebuildEvidenceReceiverElection(t *testing.T) {
	g := graph.New()
	method, target := "p/s.py::Server.Run", "p/c.py::Counter.Raw"
	first, second := "p/a.py::Server.f", "p/z.py::Server.f"
	g.AddBatch([]*graph.Node{
		{ID: method, Kind: graph.KindMethod, Language: "python", Meta: map[string]any{"receiver": "Server"}},
		{ID: target, Kind: graph.KindMethod, Name: "Actual", Meta: map[string]any{"receiver": "Counter"}},
		{ID: second, Kind: graph.KindField, Name: "f", Meta: map[string]any{"receiver": "Server"}},
		{ID: first, Kind: graph.KindField, Name: "f", Meta: map[string]any{"receiver": "Server"}},
		{ID: "p/z.py::Counter.n", Kind: graph.KindField, Name: "n", Meta: map[string]any{"receiver": "Counter"}},
		{ID: "q/s.py::Server.f", Kind: graph.KindField, Name: "f", Meta: map[string]any{"receiver": "Server"}},
	}, []*graph.Edge{
		{From: method, To: target, Kind: graph.EdgeCalls, FilePath: "p/s.py", Line: 9, Meta: map[string]any{"recv_field": "f"}},
		{From: method, To: "unresolved::Store", Kind: graph.EdgeCalls, FilePath: "p/s.py", Line: 4, Meta: map[string]any{"recv_field": "f"}},
		{From: method, To: target, Kind: graph.EdgeCalls, FilePath: "p/s.py", Line: 1}, // no receiver tag
		{From: target, To: "p/z.py::Counter.n", Kind: graph.EdgeWrites, FilePath: "p/c.py", Line: 2},
		{From: method, To: first, Kind: graph.EdgeWrites, FilePath: "p/s.py", Line: 2},
		{From: method, To: first, Kind: graph.EdgeReads, FilePath: "p/s.py", Line: 9},               // read wins despite later line
		{From: method, To: second, Kind: graph.EdgeWrites, FilePath: "p/s.py", Line: 3},             // own seed, not canonical collision
		{From: method, To: "q/s.py::Server.f", Kind: graph.EdgeWrites, FilePath: "p/s.py", Line: 3}, // foreign owner
	})
	prior := &graph.Edge{From: method, To: first, Kind: graph.EdgeAccessesField, Line: 9, Origin: graph.OriginASTResolved, Confidence: 0.5, Meta: map[string]any{"access": "read"}}
	g.AddEdge(prior)
	var r rebuildEvidenceReceiver
	if err := r.Observe(g, true); err != nil {
		t.Fatal(err)
	}
	b := r.Before
	if len(b.Methods) != 2 || len(b.Fields) != 4 || len(b.Writes) != 3 || len(b.Calls) != 2 || len(b.Direct) != 3 || len(b.Accesses) != 1 {
		t.Fatalf("wrong projection cardinalities: %+v", b)
	}
	if b.Fields[1].ID != first || !b.Fields[1].Canonical || b.Fields[2].ID != second || b.Fields[2].Canonical {
		t.Fatalf("wrong field election: %+v", b.Fields)
	}
	if b.Calls[0].TargetPresent || b.Calls[0].CalleeName != "Store" || !b.Calls[1].TargetPresent || b.Calls[1].CalleeName != "Actual" {
		t.Fatalf("wrong point target or call order: %+v", b.Calls)
	}
	if b.Direct[1].Input.Identity.Kind != graph.EdgeReads || b.Direct[1].Input.Identity.Line != 9 || !b.Direct[1].Winner || b.Direct[2].Winner {
		t.Fatalf("wrong direct source election: %+v", b.Direct)
	}
	// Simulate the native boundary's store change without calling synthesis
	// from the observer; verify whole independent payload snapshots.
	prior.Meta["access"] = "write"
	prior.Confidence = 0.75
	if err := r.Observe(g, false); err != nil {
		t.Fatal(err)
	}
	if !r.Complete || len(r.After) != 1 || b.Accesses[0].Edge.Meta["access"] != "read" ||
		r.After[0].Edge.Meta["access"] != "write" || b.Accesses[0].ConfidenceBits != math.Float64bits(0.5) ||
		r.After[0].Edge.Confidence != 0.75 {
		t.Fatalf("whole payload not independent: before=%+v after=%+v", b.Accesses, r.After)
	}
	if err := r.Observe(g, false); err == nil {
		t.Fatal("repeated after accepted")
	}
	var invalid rebuildEvidenceReceiver
	if err := invalid.Observe(g, false); err == nil {
		t.Fatal("after without before accepted")
	}
	prior.Meta["unsupported"] = []string{"x"}
	if err := invalid.Observe(g, true); err == nil || invalid.BeforeSeen || invalid.Complete {
		t.Fatal("unsupported whole payload accepted or partial snapshot published")
	}
	budget := rebuildReceiverBudget{"fixture", 1, 3}
	if err := budget.take(4); err == nil {
		t.Fatal("retained text cap bypassed")
	}
	if err := budget.take(3); err != nil {
		t.Fatal(err)
	}
	if err := budget.take(0); err == nil {
		t.Fatal("retained row cap bypassed")
	}
}
