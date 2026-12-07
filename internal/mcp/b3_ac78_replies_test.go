package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"slices"
	"strconv"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/query"
	"go.uber.org/zap"
)

type ac78Handler func(*Server, context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)

type ac78Request struct {
	label, tool, args string
	handle            ac78Handler
	wantTag           bool
	allowToolError    bool
}

type ac78Reply struct {
	Name             string                 `json:"name"`
	Request          json.RawMessage        `json:"request"`
	Reply            *mcplib.CallToolResult `json:"reply"`
	ETag             *string                `json:"etag"`
	Panic            string                 `json:"panic,omitempty"`
	AnalysisSnapshot *ac78AnalysisSnapshot  `json:"analysis_snapshot,omitempty"`
	TextIndex        string                 `json:"text_index,omitempty"`
	CommunityMembers *map[string][]string   `json:"community_members,omitempty"`
}

type ac78AnalysisSnapshot struct {
	State            string `json:"state"`
	Epoch            uint64 `json:"epoch,omitempty"`
	EdgeIdentity     int    `json:"edge_identity"`
	Nodes            int    `json:"nodes"`
	Edges            int    `json:"edges"`
	AnalysisRevision uint64 `json:"analysis_revision"`
}

type ac78TextSource struct {
	indexer *indexer.Indexer
	name    string
}

var ac78MixedRequests = []ac78Request{
	{"trace_path_report", "trace_path", `{"source_id":"z.go::Read","sink_id":"z.go::report","include_references":false}`, (*Server).handleTracePath, false, false},
	{"smart_context_on", "smart_context", `{"task":"report","entry_point":"z.go::Read","max_symbols":5,"include_call_paths":true}`, (*Server).handleSmartContext, true, false},
	{"smart_context_off", "smart_context", `{"task":"report","entry_point":"z.go::Read","max_symbols":5,"include_call_paths":false}`, (*Server).handleSmartContext, true, false},
	{"walk_graph_mixed", "walk_graph", `{"id":"z.go::Read","edge_kinds":"calls,consumes","direction":"out","max_depth":1}`, (*Server).handleWalkGraph, false, false},
	{"graph_query_mixed", "graph_query", `{"query":"nodes kind=function name~^Read$ | traverse calls,consumes out"}`, (*Server).handleGraphQuery, false, false},
	{"get_call_chain", "get_call_chain", `{"id":"z.go::Read","depth":2}`, (*Server).handleGetCallChain, false, false},
	{"get_callers_report", "get_callers", `{"id":"z.go::report","depth":2}`, (*Server).handleGetCallers, false, false},
	{"get_callers_println", "get_callers", `{"id":"builtin::go::println","depth":1}`, (*Server).handleGetCallers, false, true},
	{"find_usages_len", "find_usages", `{"id":"builtin::go::len","min_tier":"text_matched"}`, (*Server).handleFindUsages, false, true},
	{"find_usages_println", "find_usages", `{"id":"builtin::go::println","min_tier":"text_matched"}`, (*Server).handleFindUsages, false, true},
	{"find_usages_report", "find_usages", `{"id":"z.go::report","min_tier":"text_matched"}`, (*Server).handleFindUsages, false, false},
	{"get_symbol_read", "get_symbol", `{"id":"z.go::Read","detail":"full"}`, (*Server).handleGetSymbol, false, false},
	{"get_dependencies", "get_dependencies", `{"id":"z.go::Read","depth":1}`, (*Server).handleGetDependencies, false, false},
	{"get_dependents", "get_dependents", `{"id":"z.go::report","depth":1}`, (*Server).handleGetDependents, false, false},
	{"explore", "explore", `{"task":"Read","max_symbols":3}`, (*Server).handleExplore, false, false},
	{"get_test_targets", "get_test_targets", `{"ids":"z.go::Read,z.go::report"}`, (*Server).handleGetTestTargets, false, false},
	{"prefetch_context", "prefetch_context", `{"recent_symbols":"z.go::Read","include_source":false}`, (*Server).handlePrefetchContext, false, false},
	{"get_untested_symbols", "get_untested_symbols", `{"file_prefix":"z.go"}`, (*Server).handleGetUntestedSymbols, false, false},
	{"get_symbol_shared", "get_symbol", `{"id":"env::SHARED","detail":"full"}`, (*Server).handleGetSymbol, false, false},
	{"batch_symbols_mixed", "batch_symbols", `{"ids":["z.go::Read","z.go::report","env::SHARED"],"include_source":false}`, (*Server).handleBatchSymbols, true, false},
	{"get_editing_context", "get_editing_context", `{"path":"z.go","detail":"full"}`, (*Server).handleGetEditingContext, true, false},
	{"nav_read", "nav", `{"action":"goto","id":"z.go::Read"}`, (*Server).handleNav, false, false},
	{"graph_stats", "graph_stats", `{}`, (*Server).handleGraphStats, false, false},
	{"search_symbols", "search_symbols", `{"query":"Read","assist":"off","debug":true}`, (*Server).handleSearchSymbols, false, false},
	{"explain_change_impact", "explain_change_impact", `{"ids":"z.go::Read,z.go::report"}`, (*Server).handleEnhancedChangeImpact, false, false},
	{"check_references", "check_references", `{"symbol_id":"z.go::report"}`, (*Server).handleCheckReferences, false, false},
	{"get_edit_plan", "get_edit_plan", `{"ids":"z.go::report"}`, (*Server).handleGetEditPlan, false, false},
	{"suggest_pattern", "suggest_pattern", `{"id":"z.go::report"}`, (*Server).handleSuggestPattern, false, false},
	{"analyze_dead_code", "analyze", `{"kind":"dead_code"}`, (*Server).handleAnalyze, false, false},
	{"analyze_impact", "analyze", `{"kind":"impact","id":"z.go::report","refresh_cochange":false}`, (*Server).handleAnalyze, false, false},
}

func ac78Replies(t *testing.T, full, selected ac78Capture, evidence map[string][]byte, checks *ac78Checks) {
	t.Helper()
	cases := []struct {
		name     string
		capture  ac78Capture
		graph    string
	}{
		{name: "selected", capture: selected},
		{name: "full", capture: full},
		{name: "control", graph: "control-graph.ndjson"},
	}
	requests := append(slices.Clone(ac78MixedRequests), ac78ExtraRequests...)
	requests = append(requests, ac78TopologyRequests("z.go::Read", `len("a")`, "z.go", false)...)
	for _, c := range cases {
		capture := c.capture
		text := ac78TextSource{capture.idx, "native-" + c.name}
		if c.graph != "" {
			data, err := ac78Data.ReadFile(ac78DataDir + c.graph)
			if c.name == "control" && errors.Is(err, fs.ErrNotExist) {
				evidence["replies/control-status.json"] = []byte("{\"control\":\"absent\"}\n")
				evidence["replies/control/replies.ndjson"] = []byte("{\"control\":\"absent\"}\n")
				continue
			}
			require.NoError(t, err, c.graph)
			if c.name == "control" {
				status, err := json.Marshal(map[string]string{"control": "present", "sha256": ac78Digest(data)})
				require.NoError(t, err)
				evidence["replies/control-status.json"] = append(status, '\n')
			}
			capture = ac78LoadGraph(t, data, full.idx.RootPath())
			text = ac78TextSource{full.idx, "native-full"}
		}
		evidence["replies/"+c.name+"/replies.ndjson"] = ac78RunRequests(t, c.name, capture, requests, checks, text)
	}
}

func ac78RunRequests(t *testing.T, arm string, capture ac78Capture, requests []ac78Request, checks *ac78Checks, text ac78TextSource) []byte {
	t.Helper()
	if _, sqlite := capture.store.(*store_sqlite.Store); sqlite {
		for _, probe := range requests[:max(0, len(requests)-1)] {
			require.NotEqual(t, "get_communities", probe.tool, "%s: get_communities must be last on SQLite", arm)
		}
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	for _, probe := range requests {
		store, idx := capture.store, capture.idx
		if capture.replay != nil {
			// Native graph.Graph readers can return the stored pointers. Keep
			// a handler's reply enrichment out of later requests' input.
			store = capture.replay()
			idx = ac78NewIndexer(store)
			idx.SetRootPath(capture.idx.RootPath())
		}
		engine := query.NewEngine(store)
		engine.SetSearch(capture.search)
		srv := NewServer(engine, store, idx, nil, zap.NewNop(), nil)
		var req mcplib.CallToolRequest
		args := make(map[string]any)
		require.NoError(t, json.Unmarshal([]byte(probe.args), &args), probe.label)
		if _, explicit := args["format"]; !explicit {
			args["format"] = "json"
		}
		req.Params.Name = probe.tool
		req.Params.Arguments = args
		request, err := json.Marshal(req)
		require.NoError(t, err, probe.label)
		row := ac78Reply{Name: probe.label, Request: request}
		if probe.tool == "find_declaration" {
			require.NotNil(t, text.indexer, "native fixture text index for %s", arm)
			require.Equal(t, idx.RootPath(), text.indexer.RootPath(), "text root for %s", arm)
			// Only this handler borrows the native file ledger. Its reader and
			// engine still serve the exact replay graph for the declaration join.
			srv.indexer = text.indexer
			row.TextIndex = text.name
		}
		res, err := func() (res *mcplib.CallToolResult, err error) {
			defer func() {
				if r := recover(); r != nil {
					row.Panic = fmt.Sprint(r)
					res, err = nil, fmt.Errorf("panic: %s", row.Panic)
				}
			}()
			if probe.tool == "get_communities" {
				// The loop creates a private server per request. Populate only this
				// one, synchronously, so it cannot answer with a pending placeholder.
				srv.populateAnalysisContext(t.Context(), true, false)
				srv.analysisMu.RLock()
				ready := srv.analysisSnapshotCurrentLocked()
				srv.analysisMu.RUnlock()
				if !ready {
					return nil, errors.New("get_communities: no current analysis snapshot")
				}
			}
			return probe.handle(srv, t.Context(), req)
		}()
		label := arm + "/" + probe.label
		var handlerError string
		if err != nil {
			handlerError = err.Error()
		}
		checks.equal(t, label+"/handler-error", "", handlerError)
		expectedIsError := []bool{false}
		if arm == "control" && probe.allowToolError {
			expectedIsError = append(expectedIsError, true)
		}
		var isError any
		var contents []mcplib.Content
		if res != nil {
			isError, contents = res.IsError, res.Content
		}
		observedIsError, hasReply := isError.(bool)
		checks.record(t, label+"/is-error", expectedIsError, isError, hasReply && slices.Contains(expectedIsError, observedIsError))
		var etag *string
		var jsonText string
		for _, content := range contents {
			if text, ok := content.(mcplib.TextContent); ok && json.Valid([]byte(text.Text)) {
				jsonText = text.Text
				var tags struct {
					ETag *string `json:"etag"`
				}
				if json.Unmarshal([]byte(text.Text), &tags) == nil && tags.ETag != nil {
					etag = tags.ETag
				}
			}
		}
		// Non-JSON native text (e.g. explore) remains part of the SDK reply.
		checks.record(t, label+"/content", "at least one item", len(contents), len(contents) > 0)
		if probe.label == "walk_graph_mixed" && (arm == "full" || arm == "selected") {
			ac78CheckMixedWalk(t, arm, jsonText, checks)
		}
		if probe.wantTag {
			var tag string
			if etag != nil {
				tag = *etag
			}
			checks.record(t, label+"/etag", "nonempty", tag, tag != "")
		}
		switch probe.tool {
		case "get_repo_outline", "get_architecture", "get_communities":
			srv.analysisMu.RLock()
			state := "cold"
			token := srv.currentCommunityToken()
			if srv.analysisSnapshotCurrentLocked() {
				state = "populated"
				token = srv.communitiesToken
			}
			row.AnalysisSnapshot = &ac78AnalysisSnapshot{
				State: state, Epoch: srv.analysisEpoch, EdgeIdentity: token.edgeIdentity,
				Nodes: token.nodeCount, Edges: token.edgeCount, AnalysisRevision: token.analysisRevision,
			}
			srv.analysisMu.RUnlock()
			want := "cold"
			if probe.tool == "get_communities" {
				want = "populated"
				members := make(map[string][]string)
				if scoped := srv.communitiesInSessionScope(t.Context(), srv.getCommunities()); scoped != nil {
					for _, c := range scoped.Communities {
						ids := slices.Clone(c.Members)
						slices.Sort(ids)
						members[c.ID] = ids
					}
				}
				row.CommunityMembers = &members
			}
			checks.equal(t, label+"/snapshot-state", want, state)
		case "find_declaration":
			var found struct {
				Scanned int `json:"use_sites_scanned"`
			}
			_ = json.Unmarshal([]byte(jsonText), &found)
			checks.equal(t, label+"/use-sites-scanned", 1, found.Scanned)
		}
		row.Reply, row.ETag = res, etag
		require.NoError(t, enc.Encode(row))
	}
	return out.Bytes()
}

var ac78NativeSites = []struct {
	line   int
	target string
}{
	{8, "builtin::go::len"},
	{9, "builtin::go::println"},
}

func ac78CallTargets(edges []*graph.Edge, line int) []string {
	targets := []string{}
	for _, e := range edges {
		if e != nil && e.Kind == graph.EdgeCalls && e.From == "z.go::Read" && e.FilePath == "z.go" && e.Line == line {
			targets = append(targets, e.To)
		}
	}
	slices.Sort(targets)
	return targets
}

func ac78CheckMixedWalk(t *testing.T, arm, text string, checks *ac78Checks) {
	t.Helper()
	var reply struct {
		Nodes []graph.Node  `json:"nodes"`
		Edges []*graph.Edge `json:"edges"`
	}
	label := arm + "/walk_graph_mixed"
	err := json.Unmarshal([]byte(text), &reply)
	var decodeError string
	if err != nil {
		decodeError = err.Error()
	}
	checks.equal(t, label+"/decode-error", "", decodeError)
	owner := "z.go"
	if arm == "full" {
		owner = "a.py"
	}
	owners := []string{}
	for _, n := range reply.Nodes {
		if n.ID == "env::SHARED" {
			owners = append(owners, n.FilePath)
		}
	}
	checks.equal(t, label+"/env::SHARED-owner", []string{owner}, owners)
	for _, site := range ac78NativeSites {
		checks.equal(t, fmt.Sprintf("%s/call-line-%d", label, site.line), []string{site.target}, ac78CallTargets(reply.Edges, site.line))
	}
}

func ac78LoadGraph(t *testing.T, data []byte, root string) ac78Capture {
	t.Helper()
	var nodes []*graph.Node
	var edges []*graph.Edge
	var canonical [][]byte
	seen := make(map[string]bool)
	for i, line := range bytes.Split(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'}) {
		var row []json.RawMessage
		require.NoError(t, json.Unmarshal(line, &row), "control row %d", i+1)
		require.Len(t, row, 3, "control row %d", i+1)
		var fam string
		require.NoError(t, json.Unmarshal(row[0], &fam))
		switch fam {
		case "N":
			var n ac78Node
			require.NoError(t, ac78Decode(row[2], &n))
			var id string
			require.NoError(t, json.Unmarshal(row[1], &id))
			require.NotEmpty(t, id)
			require.NotEmpty(t, n.Kind)
			require.Equal(t, id, n.ID)
			key := "N\x00" + id
			require.False(t, seen[key], "duplicate %s", id)
			seen[key] = true
			n.Node.Meta = n.Meta
			b, err := ac78NodeRow(&n.Node)
			require.NoError(t, err)
			canonical = append(canonical, b)
			nodes = append(nodes, &n.Node)
		case "E":
			var e ac78Edge
			require.NoError(t, ac78Decode(row[2], &e))
			require.NotEmpty(t, e.From)
			require.NotEmpty(t, e.To)
			require.NotEmpty(t, e.Kind)
			key, err := json.Marshal(ac78EdgeKey(&e.Edge))
			require.NoError(t, err)
			require.JSONEq(t, string(key), string(row[1]))
			identity := "E\x00" + string(key)
			require.False(t, seen[identity], "duplicate %s", key)
			seen[identity] = true
			require.Len(t, e.ConfidenceBits, 16)
			bits, err := strconv.ParseUint(e.ConfidenceBits, 16, 64)
			require.NoError(t, err)
			e.Edge.Meta = e.Meta
			e.Confidence = math.Float64frombits(bits)
			b, err := ac78EdgeRow(&e.Edge)
			require.NoError(t, err)
			canonical = append(canonical, b)
			edges = append(edges, &e.Edge)
		default:
			t.Fatalf("unsupported control family on row %d: %q", i+1, fam)
		}
	}
	require.NotEmpty(t, nodes, "empty control graph")
	// AddEdge does not rematerialize removed builtin sentinels. Graph.AddBatch
	// and SQLite edge writes do; using them here would change the node budget.
	replay := func() graph.Store {
		store := graph.New()
		for _, n := range nodes {
			item := *n
			item.Meta = maps.Clone(n.Meta)
			store.AddNode(&item)
		}
		for _, e := range edges {
			item := *e
			item.Meta = maps.Clone(e.Meta)
			store.AddEdge(&item)
		}
		return store
	}
	store := replay()
	actual, err := ac78GraphNDJSON(store.AllNodes(), store.AllEdges())
	require.NoError(t, err)
	require.Equal(t, string(ac78NDJSON(canonical)), string(actual), "control graph changed on native load")
	require.Len(t, nodes, store.NodeCount())
	require.Len(t, edges, store.EdgeCount())
	idx := ac78NewIndexer(store)
	idx.SetRootPath(root)

	// Requests use exact existing identifiers for search; native SQLite tier 0
	// reads the node-name index, not FTS documents. Never index relations here.
	searchStore := ac78Open(t)
	require.NoError(t, searchStore.AddBatchChecked(nodes, nil))
	backend := ac78NewIndexer(searchStore).Search()
	return ac78Capture{store: store, idx: idx, search: backend, replay: replay}
}

func ac78Decode(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	return dec.Decode(dst)
}
