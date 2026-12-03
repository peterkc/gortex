package store_pebble

import (
	"bytes"
	"errors"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// RebuildContractMatchStats describes selected input sizes and the excluded
// canonical RPC service-level sites, not independent truth or completeness.
type RebuildContractMatchStats struct {
	ExactBucketMax, RPCServiceMax, TRPCProcedureMax int
	ServiceConsumers, ServiceProviders              int
	AmbiguousConsumerRecords                        int
}

func rebuildMatchScratch(tag byte, fields ...string) []byte {
	return keyStrings(append(rebuildContractRecordKey('x'), tag), fields...)
}

func rebuildMatchScope(tag byte, family, group string, c contracts.Contract, tail ...string) []byte {
	return keyStrings(rebuildMatchScratch(tag, family, c.RepoPrefix, c.EffectiveWorkspace(), c.EffectiveProject(), group), tail...)
}

func rebuildMatchRecordKey(c contracts.Contract) []byte {
	return appendKeyLine(keyStrings(nil, c.ID, string(c.Role), c.FilePath, c.SymbolID, c.RepoPrefix), c.Line)
}

type rebuildMatchRecord struct {
	contracts.Contract
	family, group, detail string
}

// AddMatchRecord captures a selected representative in the existing C3 lease.
// Only compact matcher and site data enter the private index, not shape data.
func (r *RebuildContractRecords) AddMatchRecord(c contracts.Contract) error {
	if err := r.ready(); err != nil {
		return err
	}
	if c.Role != contracts.RoleConsumer && c.Role != contracts.RoleProvider {
		return nil
	}
	canonicalFamily, canonicalGroup, canonicalDetail := contracts.CanonicalMatchCohort(c)
	c.Meta = nil
	c.Confidence = 0
	put := func(family, group, detail string) error {
		e := contractFactsEncoder{}
		writeFactRecord(&e, c)
		e.strings(canonicalFamily, canonicalGroup, canonicalDetail)
		if e.err != nil {
			return e.err
		}
		key := append(rebuildMatchScope('r', family, group, c, string(c.Role), detail), rebuildMatchRecordKey(c)...)
		if err := r.build.putRebuildScratch(key, e.buf, goldBufferBytes, "contract match record"); err != nil {
			return err
		}
		return addPendingCount(r.build.pending, rebuildMatchScope('n', family, group, c), 1)
	}
	if err := put("exact", c.ID, ""); err != nil || canonicalGroup == "" {
		return err
	}
	if err := put(canonicalFamily, canonicalGroup, canonicalDetail); err != nil {
		return err
	}
	if canonicalFamily != "trpc" || c.Role != contracts.RoleProvider {
		return nil
	}
	key := rebuildMatchScope('t', canonicalFamily, canonicalGroup, c)
	router := appendKeyString(nil, canonicalDetail)
	first, err := pendingGet(r.build.pending, key, copyValue)
	if err != nil {
		return err
	}
	if first == nil {
		return r.build.putRebuildScratch(key, router, goldBufferBytes, "tRPC router")
	}
	if !bytes.Equal(first, router) {
		return r.build.putRebuildScratch(rebuildMatchScope('a', canonicalFamily, canonicalGroup, c), nil, goldBufferBytes, "ambiguous tRPC router")
	}
	return nil
}

// VisitMatchEdges runs the exact pass, then the two native orphan passes.
// Pair discovery is independent of publishable symbols and the R1 exclusions.
// Prefix scans retain one record at a time, even in a large cohort.
func (r *RebuildContractRecords) VisitMatchEdges(yield func(*graph.Edge, string) error) (stats RebuildContractMatchStats, err error) {
	if err := r.ready(); err != nil {
		return stats, err
	}
	for _, bucket := range []struct {
		family string
		peak   *int
	}{{"exact", &stats.ExactBucketMax}, {"rpc", &stats.RPCServiceMax}, {"trpc", &stats.TRPCProcedureMax}} {
		if err := pendingVisit(r.ctx, r.build.pending, rebuildMatchScratch('n', bucket.family), func(row row) error {
			n, err := decodeCount(row.value)
			*bucket.peak = max(*bucket.peak, n)
			return err
		}); err != nil {
			return stats, err
		}
	}
	err = r.visitMatchEdges(yield, &stats)
	return stats, err
}

func (r *RebuildContractRecords) visitMatchEdges(yield func(*graph.Edge, string) error, stats *RebuildContractMatchStats) error {
	for _, role := range []contracts.Role{contracts.RoleConsumer, contracts.RoleProvider} {
		if err := r.visitMatchRecords(rebuildMatchScratch('r', "exact"), func(c rebuildMatchRecord) (bool, error) {
			if c.Role != role {
				return true, nil
			}
			other := contracts.RoleProvider
			if role == contracts.RoleProvider {
				other = contracts.RoleConsumer
			}
			exact := rebuildMatchScope('r', "exact", c.ID, c.Contract, string(other))
			matched, err := rebuildGuardHasPrefix(r.ctx, r.build.pending, exact)
			if err != nil {
				return false, err
			}
			if !matched {
				return true, r.visitCanonicalMatch(c, other, stats)
			}
			if role == contracts.RoleConsumer {
				err = r.visitMatchRecords(exact, func(p rebuildMatchRecord) (bool, error) {
					ambiguous, err := r.recordMatchTarget(c.Contract, p.Contract)
					return !ambiguous, err
				})
			}
			return true, err
		}); err != nil {
			return err
		}
	}
	return r.visitMatchRecords(rebuildMatchScratch('r', "exact"), func(c rebuildMatchRecord) (bool, error) {
		if c.Role != contracts.RoleConsumer {
			return true, nil
		}
		key := append(rebuildMatchScratch('v'), rebuildMatchRecordKey(c.Contract)...)
		target, err := r.matchVote(key)
		if err != nil || target == nil {
			return true, err
		}
		if *target == "" {
			stats.AmbiguousConsumerRecords++
			return true, nil
		}
		e := &graph.Edge{From: c.SymbolID, To: *target, Kind: graph.EdgeMatches,
			FilePath: c.FilePath, Line: c.Line, Confidence: 1, ConfidenceLabel: "EXTRACTED", Origin: graph.OriginASTResolved}
		return true, yield(e, c.RepoPrefix)
	})
}

func (r *RebuildContractRecords) visitCanonicalMatch(record rebuildMatchRecord, other contracts.Role, stats *RebuildContractMatchStats) error {
	c := record.Contract
	family, group, detail := record.family, record.group, record.detail
	if group == "" {
		return nil
	}
	if family == "trpc" {
		ambiguous, err := r.matchMarker(rebuildMatchScope('a', family, group, c))
		if err != nil || ambiguous {
			return err
		}
	}
	if c.Role == contracts.RoleProvider {
		joined, err := r.matchMarker(append(rebuildMatchScratch('j'), rebuildMatchRecordKey(c)...))
		if err != nil || joined {
			return err
		}
	}
	prefix := rebuildMatchScope('r', family, group, c, string(other))
	if family == "rpc" && detail != "" {
		// Method orphans prefer the same method. Only a genuine empty
		// method bucket falls back to the service-level counterpart.
		method := appendKeyString(bytes.Clone(prefix), detail)
		hasMethod, err := rebuildGuardHasPrefix(r.ctx, r.build.pending, method)
		if err != nil {
			return err
		}
		if hasMethod {
			prefix = method
		} else {
			prefix = appendKeyString(prefix, "")
		}
	}
	return r.visitMatchRecords(prefix, func(item rebuildMatchRecord) (bool, error) {
		consumer, provider := c, item.Contract
		if c.Role == contracts.RoleProvider {
			consumer, provider = provider, consumer
		} else if err := r.putMatchMarker('j', provider); err != nil {
			return false, err
		}
		// A canonical service-level pair is outside b2 coverage, not a
		// competing vote against an exact or method-level match.
		if family == "rpc" && (detail == "" || item.detail == "") {
			if consumer.SymbolID == "" || provider.SymbolID == "" || consumer.SymbolID == provider.SymbolID {
				return true, nil // Native would not emit this pair.
			}
			if (c.Role == contracts.RoleConsumer && detail == "") || (c.Role == contracts.RoleProvider && item.detail == "") {
				if err := r.countMatchExclusion('c', consumer, &stats.ServiceConsumers); err != nil {
					return false, err
				}
			}
			if (c.Role == contracts.RoleProvider && detail == "") || (c.Role == contracts.RoleConsumer && item.detail == "") {
				if err := r.countMatchExclusion('p', provider, &stats.ServiceProviders); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		_, err := r.recordMatchTarget(consumer, provider)
		return true, err // Still visit every canonical counterpart for the phase markers.
	})
}

func (r *RebuildContractRecords) recordMatchTarget(c, p contracts.Contract) (ambiguous bool, err error) {
	if c.SymbolID == "" || p.SymbolID == "" || c.SymbolID == p.SymbolID {
		return false, nil
	}
	if c.RepoPrefix != p.RepoPrefix || c.EffectiveWorkspace() != p.EffectiveWorkspace() || c.EffectiveProject() != p.EffectiveProject() {
		return false, invalid("contract match escaped its scope")
	}
	if n, err := r.build.pendingNode(p.SymbolID); err != nil || n == nil {
		return false, err // mutation: filter the absent target before it can compete
	}
	key := append(rebuildMatchScratch('v'), rebuildMatchRecordKey(c)...)
	// Absent is unseen, empty is ambiguous, and a nonempty value is the
	// sole candidate symbol. Do not let later evidence unmark ambiguity.
	prior, err := r.matchVote(key)
	if err != nil {
		return false, err
	}
	if prior == nil {
		return false, r.build.putRebuildScratch(key, []byte(p.SymbolID), goldBufferBytes, "contract match vote")
	}
	if *prior == p.SymbolID || *prior == "" {
		return *prior == "", nil
	}
	return true, r.putMatchMarker('v', c)
}

func (r *RebuildContractRecords) matchVote(key []byte) (*string, error) {
	return pendingGet(r.build.pending, key, func(raw []byte) (*string, error) {
		value := string(raw)
		return &value, nil
	})
}

func (r *RebuildContractRecords) matchMarker(key []byte) (bool, error) {
	return pendingGet(r.build.pending, key, func(raw []byte) (bool, error) {
		if len(raw) != 0 {
			return false, invalid("invalid contract match marker")
		}
		return true, nil
	})
}

func (r *RebuildContractRecords) putMatchMarker(tag byte, c contracts.Contract) error {
	return r.build.putRebuildScratch(append(rebuildMatchScratch(tag), rebuildMatchRecordKey(c)...), nil, goldBufferBytes, "contract match marker")
}

func (r *RebuildContractRecords) countMatchExclusion(tag byte, c contracts.Contract, count *int) error {
	seen, err := r.matchMarker(append(rebuildMatchScratch(tag), rebuildMatchRecordKey(c)...))
	if err != nil || seen {
		return err
	}
	*count += 1
	return r.putMatchMarker(tag, c)
}

func (r *RebuildContractRecords) visitMatchRecords(prefix []byte, yield func(rebuildMatchRecord) (bool, error)) (err error) {
	it, err := r.build.pending.NewIterWithContext(r.ctx, &pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ok := it.First(); ok; ok = it.Next() {
		if err := r.ctx.Err(); err != nil {
			return err
		}
		value, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		d := recordCursor{buf: value}
		item := rebuildMatchRecord{Contract: readFactRecord(&d), family: d.str(), group: d.str(), detail: d.str()}
		if err := d.finish(); err != nil {
			return err
		}
		next, err := yield(item)
		if err != nil || !next {
			return errors.Join(err, it.Error(), r.ctx.Err())
		}
	}
	return errors.Join(it.Error(), r.ctx.Err())
}
