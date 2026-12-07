package mcp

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
