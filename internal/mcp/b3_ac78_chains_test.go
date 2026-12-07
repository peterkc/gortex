package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/resolver"
)

type ac78ChainSpec struct {
	From   string `json:"from"`
	Middle string `json:"middle"`
	Sink   string `json:"sink"`
}

func (c ac78ChainSpec) requests(single bool) []ac78Request {
	requests := []ac78Request{{"trace", "trace_path", fmt.Sprintf(`{"source_id":%q,"sink_id":%q,"include_references":false}`, c.From, c.Sink), (*Server).handleTracePath, false, false}}
	if single {
		_, task, _ := strings.Cut(c.From, "::")
		for _, probe := range []struct{ label, entry string }{{"sink_pack", c.Sink}, {"middle_pack", c.Middle}} {
			for _, on := range []bool{true, false} {
				label := probe.label + "_off"
				if on {
					label = probe.label + "_on"
				}
				requests = append(requests, ac78Request{label, "smart_context", fmt.Sprintf(`{"task":%q,"entry_point":%q,"max_symbols":2,"include_call_paths":%t,"include_flows":false}`, task, probe.entry, on), (*Server).handleSmartContext, true, false})
			}
		}
	}
	return requests
}

func ac78ChainCases(t *testing.T, base string, roots map[string]string, evidence map[string][]byte, checks *ac78Checks) {
	t.Helper()
	for _, name := range []string{"chain-single", "chain-double"} {
		single := name == "chain-single"
		capture := ac78CaseIndex(t, base, name, roots, evidence, checks)
		prefix := "capture/" + name + "/"
		replyPrefix := "replies/" + name + "/"
		var c ac78ChainSpec
		evidence[prefix+"case.json"] = ac78CaseInput(t, name+"/case.json", &c)
		requests := append(c.requests(single), ac78TopologyRequests(c.From, "start().open().push()", "src/f.ts", false)...)
		text := ac78TextSource{capture.idx, "native-" + name}
		type variant struct {
			name  string
			sites []int
		}
		variants := []variant{{"both", []int{0}}}
		if !single {
			variants[0].sites = []int{0, 1}
			variants = append(variants, variant{"first", []int{0}}, variant{"second", []int{1}})
		}
		sourceReply := ac78RunRequests(t, name+"-source", capture, requests, checks, text)
		evidence[replyPrefix+"source.ndjson"] = sourceReply
		rows, edits, exact := ac78CheckEdits(t, name, evidence[prefix+"graph.ndjson"], evidence, checks)
		require.Len(t, edits, len(variants[0].sites))
		ordinary := ac78FactoryWitness(t, name, capture.idx.RootPath(), evidence[prefix+"raw-graph.ndjson"], edits, evidence, checks)
		sourceProved := exact && ordinary

		fallback := name + "-fallback"
		fallbackPrefix := "capture/" + fallback + "/"
		fallbackData, err := ac78Data.ReadFile(ac78DataDir + "cases/" + fallback + "/graph.ndjson")
		require.NoError(t, err)
		evidence[fallbackPrefix+"graph.ndjson"] = fallbackData
		fallbackRows, fallbackEdits, fallbackExact := ac78CheckEdits(t, fallback, fallbackData, evidence, checks)
		require.Len(t, fallbackEdits, len(variants[0].sites))
		selected := "source"
		const inactive = "{\"control\":\"skipped\",\"reason\":\"source-fixture-proved\"}\n"
		const denied = "{\"control\":\"skipped\",\"reason\":\"source-fixture-unproved\"}\n"
		evidence[replyPrefix+"graph.ndjson"] = []byte(inactive)
		var baseline []byte
		if sourceProved {
			baseline = sourceReply
		} else {
			selected = "constructed_graph_fallback"
			graphCapture := ac78LoadGraph(t, fallbackData, capture.idx.RootPath())
			baseline = ac78RunRequests(t, name+"-graph", graphCapture, requests, checks, text)
			evidence[replyPrefix+"graph.ndjson"] = baseline
		}
		ac78PutJSON(t, evidence, prefix+"status.json", map[string]any{"input": selected, "native_before": exact, "ordinary_lookup": ordinary})
		ac78CheckChain(t, name+"/baseline", baseline, c, single, false, checks)
		for _, v := range variants {
			evidence[replyPrefix+"source-"+v.name+".ndjson"] = []byte(denied)
			evidence[replyPrefix+"graph-"+v.name+".ndjson"] = []byte(inactive)
			branch, baseRows, editList := "source", rows, edits
			if !sourceProved {
				branch, baseRows, editList = "graph", fallbackRows, fallbackEdits
				if !fallbackExact {
					evidence[replyPrefix+"graph-"+v.name+".ndjson"] = []byte("{\"control\":\"skipped\",\"reason\":\"fallback-before-mismatch\"}\n")
					continue
				}
			}
			selectedEdits := make([]ac78Edit, 0, len(v.sites))
			for _, i := range v.sites {
				selectedEdits = append(selectedEdits, editList[i])
			}
			control := ac78LoadGraph(t, ac78ApplyEdits(baseRows, selectedEdits), capture.idx.RootPath())
			label := branch + "-" + v.name
			reply := ac78RunRequests(t, name+"-"+label, control, requests, checks, text)
			evidence[replyPrefix+label+".ndjson"] = reply
			ac78CheckChain(t, name+"/"+label, reply, c, single, v.name == "both", checks)
			if single && v.name == "both" {
				old, new := ac78ChainReplies(baseline), ac78ChainReplies(reply)
				for _, probe := range []string{"middle_pack_on", "middle_pack_off"} {
					x, y := old[probe].ETag, new[probe].ETag
					checks.record(t, name+"/"+label+"/"+probe+"/refreshed-tag", "different nonempty etags", []string{x, y}, x != "" && y != "" && x != y)
				}
			}
		}
	}
}

// Run the pinned ordinary factory-chain pass independently on the unchanged
// raw parse graph. The edit may copy only the proven To into the settled row;
// the witness's new provenance stamps are not copied into the control.
func ac78FactoryWitness(t *testing.T, name, root string, raw []byte, edits []ac78Edit, evidence map[string][]byte, checks *ac78Checks) bool {
	t.Helper()
	capture := ac78LoadGraph(t, raw, root)
	type site struct {
		Name       string            `json:"name"`
		Raw        []json.RawMessage `json:"raw"`
		Resolved   []json.RawMessage `json:"resolved"`
		WantedTo   string            `json:"want_to"`
	}
	matches := func(g graph.Store, edge ac78Edge) ([]json.RawMessage, []string) {
		rows := []json.RawMessage{}
		targets := []string{}
		expr, _ := edge.Meta["receiver_expr"].(string)
		for _, e := range g.GetOutEdges(edge.From) {
			got, _ := e.Meta["receiver_expr"].(string)
			if expr != "" && got == expr && e.Kind == graph.EdgeCalls && e.FilePath == edge.FilePath && e.Line == edge.Line {
				b, err := ac78EdgeRow(e)
				require.NoError(t, err)
				rows = append(rows, b)
				targets = append(targets, e.To)
			}
		}
		return rows, targets
	}
	decodeEdge := func(row json.RawMessage) ac78Edge {
		var fields []json.RawMessage
		require.NoError(t, json.Unmarshal(row, &fields))
		require.Len(t, fields, 3)
		require.Equal(t, `"E"`, string(fields[0]))
		var edge ac78Edge
		require.NoError(t, ac78Decode(fields[2], &edge))
		require.Equal(t, graph.EdgeCalls, edge.Kind)
		return edge
	}
	before, after := capture.replay(), capture.replay()
	resolver.ResolveFactoryChains(after)
	ok := true
	witnesses := make([]site, 0, len(edits))
	for _, edit := range edits {
		native := decodeEdge(edit.Before)
		want := decodeEdge(edit.After)
		orig, rawTargets := matches(before, native)
		bound, targets := matches(after, native)
		method := native.To[strings.LastIndex(native.To, "::")+2:]
		wantedRaw := []string{"unresolved::*." + method}
		isRaw := slices.Equal(wantedRaw, rawTargets)
		checks.equal(t, name+"/ordinary-raw/"+edit.Name, wantedRaw, rawTargets)
		checks.equal(t, name+"/ordinary-target/"+edit.Name, []string{want.To}, targets)
		ok = ok && isRaw && slices.Equal(targets, []string{want.To})
		witnesses = append(witnesses, site{edit.Name, orig, bound, want.To})
	}
	ac78PutJSON(t, evidence, "capture/"+name+"/edit-witness.json", witnesses)
	return ok
}

type ac78ChainReply struct {
	ac78ObservedPack
	Found bool            `json:"found"`
	Gap   json.RawMessage `json:"gap"`
	Paths []struct {
		Nodes []string `json:"nodes"`
	} `json:"paths"`
	Callers   []string `json:"callers"`
	Recovered []struct {
		From string `json:"from"`
		To   string `json:"to"`
		Kind string `json:"kind"`
	} `json:"recovered_edges"`
	Blast struct {
		Files []struct {
			File    string   `json:"file"`
			Callers []string `json:"callers"`
		} `json:"callers_by_file"`
	} `json:"blast_radius"`
}

func ac78ChainReplies(stream []byte) map[string]ac78ChainReply {
	bodies := make(map[string]ac78ChainReply)
	for _, line := range bytes.Split(bytes.TrimSpace(stream), []byte{'\n'}) {
		var row struct {
			Name string `json:"name"`
			Reply struct {
				Structured json.RawMessage `json:"structuredContent"`
			} `json:"reply"`
		}
		var body ac78ChainReply
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		switch row.Name {
		case "trace", "sink_pack_on", "sink_pack_off", "middle_pack_on", "middle_pack_off":
			if json.Unmarshal(row.Reply.Structured, &body) == nil {
				bodies[row.Name] = body
			}
		}
	}
	return bodies
}

func ac78CheckChain(t *testing.T, label string, stream []byte, c ac78ChainSpec, single, linked bool, checks *ac78Checks) {
	t.Helper()
	bodies := ac78ChainReplies(stream)
	want := 1
	if single {
		want = 5
	}
	checks.equal(t, label+"/decoded-replies", want, len(bodies))
	trace := bodies["trace"]
	checks.equal(t, label+"/found", linked, trace.Found)
	if linked {
		checks.equal(t, label+"/gap-present", false, len(trace.Gap) != 0 && string(trace.Gap) != "null")
		var nodes []string
		if len(trace.Paths) == 1 {
			nodes = trace.Paths[0].Nodes
		}
		checks.equal(t, label+"/path", []string{c.From, c.Middle, c.Sink}, nodes)
	}
	if !single {
		return
	}
	for _, probe := range []string{"sink_pack_on", "sink_pack_off"} {
		pack := bodies[probe].InPack.CallPaths
		want := linked && probe == "sink_pack_on"
		got := len(pack) == 1 && pack[0].Root == c.From && pack[0].Anchor == c.Sink && pack[0].Length == 2
		checks.record(t, label+"/"+probe+"/anchored-path", want, pack, (want && got) || (!want && len(pack) == 0))
	}
	file, _, _ := strings.Cut(c.From, "::")
	for _, probe := range []string{"middle_pack_on", "middle_pack_off"} {
		pack := bodies[probe]
		recovered := false
		for _, edge := range pack.Recovered {
			recovered = recovered || (edge.From == c.From && edge.To == c.Middle && edge.Kind == "calls")
		}
		blast := false
		for _, group := range pack.Blast.Files {
			blast = blast || (group.File == file && slices.Contains(group.Callers, c.From))
		}
		checks.equal(t, label+"/"+probe+"/recovered-call", linked, recovered)
		checks.equal(t, label+"/"+probe+"/caller", linked, slices.Contains(pack.Callers, c.From))
		checks.equal(t, label+"/"+probe+"/blast-radius-caller", linked, blast)
	}
}
