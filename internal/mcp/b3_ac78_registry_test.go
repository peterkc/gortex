package mcp

import "fmt"

// These requests take graph-only paths through the native handlers. Keep
// source-reading, provider, and mutation paths out of the reply capture.
var ac78ExtraRequests = []ac78Request{
	{"graph_completion_mixed", "graph_completion_search", `{"query":"Read","edge_kinds":"calls,consumes","max_seed_expansion":16,"limit":25}`, (*Server).handleGraphCompletionSearch, false, false},
	{"analyze_edge_audit", "analyze", `{"kind":"edge_audit"}`, (*Server).handleAnalyze, false, false},
	{"analyze_role_read", "analyze", `{"kind":"role","path_prefix":"z.go"}`, (*Server).handleAnalyze, false, false},
	{"analyze_health_score_read", "analyze", `{"kind":"health_score","path_prefix":"z.go"}`, (*Server).handleAnalyze, false, false},
	{"analyze_connectivity_health", "analyze", `{"kind":"connectivity_health"}`, (*Server).handleAnalyze, false, false},
	{"analyze_wcc", "analyze", `{"kind":"wcc"}`, (*Server).handleAnalyze, false, false},
	{"analyze_kcore", "analyze", `{"kind":"kcore"}`, (*Server).handleAnalyze, false, false},
	{"audit_health", "audit_health", `{}`, (*Server).handleAuditHealth, false, false},
	{"winnow_symbols_read", "winnow_symbols", `{"kind":"function","path_prefix":"z.go"}`, (*Server).handleWinnowSymbols, false, false},
	{"verify_change_report", "verify_change", `{"changes":"[{\"symbol_id\":\"z.go::report\",\"new_signature\":\"func(x int)\"}]"}`, (*Server).handleVerifyChange, false, false},
}

// Run the same topology probes across native and control graphs. The bucket
// export filters out unconnected filler variables. Package coupling would
// have no unit at all for the bucket's root-level Go file.
//
// Keep get_communities last in every request list that runs on a SQLite
// store: its synchronous analysis population persists an analysis
// generation in that store, so any probe after it would start warm.
func ac78TopologyRequests(id, useSite, file string, bucket bool) []ac78Request {
	export := `{"format":"cypher"}`
	if bucket {
		export = `{"format":"cypher","kinds":"function,builtin"}`
	}
	requests := []ac78Request{
		{"get_repo_outline", "get_repo_outline", `{}`, (*Server).handleGetRepoOutline, false, false},
		{"get_cluster", "get_cluster", fmt.Sprintf(`{"id":%q,"radius":1,"limit":50}`, id), (*Server).handleGetCluster, false, false},
		{"get_architecture", "get_architecture", `{"resolution":"file"}`, (*Server).handleGetArchitecture, false, false},
		{"export_graph", "export_graph", export, (*Server).handleExportGraph, false, false},
		{"context_closure", "context_closure", fmt.Sprintf(`{"symbols":%q,"edge_kinds":"calls","max_depth":3,"max_nodes":24,"token_budget":1000}`, id), (*Server).handleContextClosure, false, false},
		{"find_declaration", "find_declaration", fmt.Sprintf(`{"use_site":%q,"path_prefix":%q,"limit":8}`, useSite, file), (*Server).handleFindDeclaration, false, false},
	}
	if !bucket {
		requests = append(requests, ac78Request{"get_coupling_metrics", "get_coupling_metrics", `{"unit":"package","package_depth":1,"limit":12}`, (*Server).handleGetCouplingMetrics, false, false})
	}
	return append(requests, ac78Request{"get_communities", "get_communities", `{}`, (*Server).handleGetCommunities, false, false})
}
