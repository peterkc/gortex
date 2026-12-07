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

func reserveRebuildPathJoin(charge RebuildCharge, parts ...string) error {
	return charge("router prefix string", RebuildSize(8, rebuildPathJoinBytes(parts...)))
}

func reserveRebuildRouterRewrite(charge, scratch RebuildCharge, c Contract, prefix string) error {
	raw, _ := c.Meta["path"].(string)
	orig, _ := c.Meta["original_path"].(string)
	if orig == "" {
		orig = raw
	}
	method, _ := c.Meta["method"].(string)
	u := rebuildPathJoinBytes(prefix, raw)
	v := RebuildSum(RebuildSize(2, u), 1) // adding braces to unbraced $names
	params := v / 2                     // every pattern consumes at least two bytes
	w := RebuildSum(v, RebuildSize(23, params), 1) // expansion to {p<decimal>} and leading slash
	// Match machines may borrow more from prior calls (D160). Fresh state
	// for these three fixed programs is bounded by the current input, or
	// the backtrack visited-state cap. At most one matcher/printer is live.
	q := min(262144, RebuildSize(25, RebuildSum(v, 1)))
	if err := scratch("router normalization scratch", RebuildSum(rebuildPrinterBytes, 32<<10, 96<<10,
		RebuildSize(128, max(256, 2*q)))); err != nil {
		return err
	}
	// Charge builder overlap, replacement buffers and strings (including
	// backing retained by substrings), param-name slots, new ID and cloned
	// meta. Other meta values still alias the paid input record.
	width := RebuildSum(8, uint64(max(len(method), len("ANY"))), w)
	return charge("router rewrite", RebuildSum(
		RebuildSize(12, RebuildSum(u, v, w, rebuildPathJoinBytes(prefix, orig), width)),
		RebuildSize(params, 256), RebuildMapBytes[string, any](uint64(len(c.Meta))+4), 256,
	))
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
		RebuildMapBytes[string, struct{}](files), RebuildAppendBytes[string](files),
	)
}
