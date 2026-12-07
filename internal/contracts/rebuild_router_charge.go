package contracts

func rebuildPathJoinBytes(parts ...string) uint64 {
	var n uint64
	for _, p := range parts {
		if p != "" {
			n = RebuildSum(n, uint64(len(p)), 1)
		}
	}
	return n
}

func rewriteRouterContractChecked(charge RebuildCharge, release func(uint64), c Contract, prefix string) (Contract, error) {
	work := charge.Scope(release)
	defer work.Close()
	raw, _ := c.Meta["path"].(string)
	orig, _ := c.Meta["original_path"].(string)
	if orig == "" {
		orig = raw
	}
	method, _ := c.Meta["method"].(string)
	u := rebuildPathJoinBytes(prefix, raw)
	original := rebuildPathJoinBytes(prefix, orig)
	v := RebuildSum(RebuildSize(2, u), 1)          // adding braces to unbraced $names
	params := v / 2                                // every pattern consumes at least two bytes
	w := RebuildSum(v, RebuildSize(23, params), 1) // expansion to {p<decimal>} and leading slash
	// Match machines may borrow more from prior calls (D160). Fresh state
	// for these three fixed programs is bounded by the current input, or
	// the backtrack visited-state cap. At most one matcher/printer is live.
	q := min(262144, RebuildSize(25, RebuildSum(v, 1)))
	if err := work.Reserve("router normalization scratch", RebuildSum(rebuildPrinterBytes, 32<<10, 96<<10,
		RebuildSize(128, max(256, 2*q)), RebuildSize(12, RebuildSum(u, v, w, original)))); err != nil {
		return Contract{}, err
	}
	// Price the new path, original path, ID, name slots and any normalization
	// backing retained by substrings. Unchanged Meta values remain aliases.
	width := RebuildSum(8, uint64(max(len(method), len("ANY"))), w)
	if err := charge("router rewrite", RebuildSum(
		RebuildSize(4, RebuildSum(w, original, width)),
		RebuildSize(params, 256), RebuildMapBytes[string, any](uint64(len(c.Meta))+4), 256,
	)); err != nil {
		return Contract{}, err
	}
	return RewriteRouterContract(c, prefix), nil
}

// RebuildOverlapBytes accounts for temporary indexes created from facts that
// borrow string backing already charged to the early owner.
func rebuildOverlapBytes(rewrites []routerRewrite, reg *Registry) uint64 {
	var rows, registryRows uint64
	for _, rw := range rewrites {
		rows = RebuildSum(rows, uint64(len(rw.list)))
	}
	reg.mu.RLock()
	for _, list := range reg.byID {
		registryRows = RebuildSum(registryRows, uint64(len(list)))
	}
	reg.mu.RUnlock()
	files := RebuildSum(rows, registryRows)
	return RebuildSum(
		RebuildMapBytes[string, []Contract](uint64(len(rewrites))), RebuildMapBytes[string, string](rows),
		RebuildMapBytes[string, struct{}](rows), RebuildMapBytes[string, struct{}](RebuildSize(2, rows)),
		RebuildMapBytes[string, struct{}](files),
	)
}
