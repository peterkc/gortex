package rebuildfallbackaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

// LinkTags is the set of excepted chooser tiers on one accepted edge.
type LinkTags uint16

const (
	// Logical observer-only budgets, not RSS limits.
	DefaultExactBudgetBytes = 128 << 20

	proposalTaken = LinkTags(1 << 15)
	sharedBucket  = len(tiers)
)

type edgeProposal struct{ before, after EdgeSite }

type liveLink struct {
	tags          LinkTags
	digest        [32]byte
	selectedKey   string
	tombstoned    bool // historical planned-successor guard
	reasserted    bool // live, untagged and still subject to exact selection
	tombstoneTags LinkTags
	// Bounded IDs fit the former padding; no retained string headers.
	deleteOrigin uint8 // zero unless currently deleted
	deleteWriter uint8
}

type fieldRow struct {
	digest    [32]byte
	decisions []FieldSite
}

type exactLineage struct {
	remaining         int
	highWater         int
	live, peak        [sharedBucket + 1]int
	turnUsed          [sharedBucket + 1]int
	failure           ExactDiagnostic
	started           time.Time
	now               func() time.Time
	checkedWrites     map[Writer]uint64
	evaluatedWrites  map[Writer]uint64
	afterLatchWrites map[Writer]uint64
	v2Reasserted     map[Writer]uint64
	failed            bool
	proposals         map[edgeProposal]LinkTags
	links             map[string]liveLink
	fields            map[string]fieldRow
}

// PublishedRow is observer evidence about an actual primary write. It is
// not a survivor until the owner-opened physical publication matches it.
type PublishedRow struct {
	Key    string      `json:"key"`
	SHA256 string      `json:"sha256"`
	Links  []Tier      `json:"links,omitempty"`
	Fields []FieldSite `json:"fields,omitempty"`
}

func StartExact(consume func(Decision)) *Observer {
	return startExact(consume, time.Now)
}

func startExact(consume func(Decision), now func() time.Time) *Observer {
	checked := make(map[Writer]uint64, len(writers))
	for _, w := range writers {
		checked[w] = 0
	}
	return start(consume, &exactLineage{
		remaining:        DefaultExactBudgetBytes,
		links:            make(map[string]liveLink),
		fields:           make(map[string]fieldRow),
		started:          now(),
		now:              now,
		checkedWrites:    checked,
		evaluatedWrites:  maps.Clone(checked),
		afterLatchWrites: maps.Clone(checked),
		v2Reasserted:     maps.Clone(checked),
	})
}

// ElapsedNS is the duration since the exact observer started, including time
// spent serializing the lineage after inspection. The refusal itself retains
// the duration at the first failing predicate.
func (o *Observer) ElapsedNS() int64 {
	if o.exact == nil {
		return 0
	}
	return max(0, o.exact.now().Sub(o.exact.started).Nanoseconds())
}

func ExactEnabled() bool {
	o := active.Load()
	return o != nil && o.exact != nil
}

// Writer identifies the checked write source. No site data is recorded.
type Writer string

const (
	WriterPending        Writer = "pending"
	WriterRelations      Writer = "relations"
	WriterCallMoves      Writer = "call_moves"
	WriterFactoryChain   Writer = "factory_chain"
	WriterValueRefs      Writer = "value_refs"
	WriterDjango         Writer = "django"
	WriterGRPC           Writer = "grpc"
	WriterExternalCalls  Writer = "external_calls"
	WriterFnValue        Writer = "fn_value"
	WriterRestore        Writer = "restore"
	WriterContracts      Writer = "contracts"
	WriterObserver       Writer = "observer"
	WriterLineageEncoder Writer = "lineage_encoder"
)

var writers = [...]Writer{WriterPending, WriterRelations, WriterCallMoves, WriterFactoryChain, WriterValueRefs, WriterDjango, WriterGRPC, WriterExternalCalls, WriterFnValue, WriterRestore, WriterContracts, WriterObserver, WriterLineageEncoder}

const (
	SiteCoverageInvalid      = "coverage_invalid"
	SiteExplicitInvalidate   = "explicit_invalidate"
	SiteProposalWithoutTurn  = "proposal_without_turn"
	SiteProposalBadTier      = "proposal_bad_tier"
	SiteSetAfterSelect       = "set_after_select"
	SiteUntaggedOverwrite    = "untagged_overwrite"
	SiteTombstoneSuccessor   = "tombstone_successor"
	SiteSelectUntagged       = "select_untagged"
	SiteEmptyFieldPayload    = "empty_field_payload"
	SiteCoverageIncomplete   = "coverage_incomplete"
	SiteProposalBudget       = "proposal_budget"
	SitePendingKeyBudget     = "pending_key_budget"
	SiteSelectedKeyBudget    = "selected_key_budget"
	SiteFieldKeyBudget       = "field_key_budget"
	SiteFieldSiteBudget      = "field_site_budget"
	SiteNestedTurn           = "nested_turn"
	SiteOpenTurn             = "open_turn"
	SiteEmptySelectedKey     = "empty_selected_key"
	SiteEmptyFieldKey        = "empty_field_key"
	SiteUnselectedLink       = "unselected_link"
	SiteRepeatProposal       = "repeat_proposal"
	SiteRepeatSelection      = "repeat_selection"
	SiteRepeatFieldKey       = "repeat_field_key"
	SiteDuplicateSelectedKey = "duplicate_selected_key"
	SiteSelectionDigest      = "selection_digest"
	SiteFieldLinkDigest      = "field_link_digest"
	SiteWorkerNotFinished    = "worker_not_finished"
	SiteLineageLimit         = "lineage_limit"
)

// ExactDiagnostic contains no site data or row keys. An empty reason means
// qualification. Refusals distinguish unknown provenance from the whole worker.
type ExactDiagnostic struct {
	Reason       string       `json:"reason"`
	Tier         Tier         `json:"tier"`
	Tiers        []Tier       `json:"tiers"`
	Site         string       `json:"site"`
	Writer       Writer       `json:"writer"`
	ElapsedNS    int64        `json:"elapsed_ns"`
	DeleteOrigin DeleteOrigin `json:"delete_origin"`
	DeleteWriter Writer       `json:"delete_writer"`
	ExactCapacity
}

// ExactCapacity reports independent peaks of successfully booked live bytes.
// Tier and shared peaks need not occur together at the overall peak.
type ExactCapacity struct {
	HighWaterBytes       int          `json:"high_water_bytes"`
	BudgetBytes          int          `json:"budget_bytes"`
	TierHighWaterBytes   map[Tier]int `json:"tier_high_water_bytes"`
	SharedHighWaterBytes int          `json:"shared_high_water_bytes"`
	// Count one invocation per checked SetLink, DeleteLink, SelectLink,
	// CheckLinkSuccessor or AcceptFields, including no-op paths and checks after refusal.
	CheckedWritesByWriter    map[Writer]uint64 `json:"checked_writes_by_writer"`
	EvaluatedWritesByWriter  map[Writer]uint64 `json:"evaluated_writes_by_writer"`
	AfterLatchWritesByWriter map[Writer]uint64 `json:"after_latch_writes_by_writer"`
	// Accepted reinsertion events, not surviving rows or V2 publication credit.
	V2ReassertedByWriter map[Writer]uint64 `json:"v2_reasserted_by_writer"`
}

// checkedWriter defaults legacy callers and never records an arbitrary code.
func (x *exactLineage) checkedWriter(fallback Writer, source []Writer) Writer {
	w := fallback
	if len(source) == 1 && slices.Contains(writers[:], source[0]) {
		w = source[0]
	}
	x.checkedWrites[w]++
	if x.failed {
		x.afterLatchWrites[w]++
	} else {
		x.evaluatedWrites[w]++
	}
	return w
}

// DeleteOrigin identifies the committed deletion's cause, not the put writer.
type DeleteOrigin string

const (
	DeleteOriginUnknown       DeleteOrigin = "unknown"
	DeleteOriginNone          DeleteOrigin = "none" // diagnostic only
	DeleteOriginPolicyRevert  DeleteOrigin = "policy_revert"
	DeleteOriginSourceReindex DeleteOrigin = "source_reindex"
	DeleteOriginReindex       DeleteOrigin = "reindex"
	DeleteOriginExplicit      DeleteOrigin = "explicit"
	DeleteOriginNodeRemoval   DeleteOrigin = "node_removal"
	DeleteOriginCallMove      DeleteOrigin = "call_move"
	DeleteOriginCSharpPartial DeleteOrigin = "csharp_partial"
	DeleteOriginEFCore        DeleteOrigin = "efcore"
	DeleteOriginExternalCalls DeleteOrigin = "external_calls"
	DeleteOriginFamilyGate    DeleteOrigin = "family_gate"
	DeleteOriginGRPC          DeleteOrigin = "grpc"
	DeleteOriginIsolation     DeleteOrigin = "isolation"
	DeleteOriginTemporal      DeleteOrigin = "temporal"
)

var deleteOrigins = [...]DeleteOrigin{
	DeleteOriginNone, DeleteOriginUnknown, DeleteOriginPolicyRevert, DeleteOriginSourceReindex,
	DeleteOriginReindex, DeleteOriginExplicit, DeleteOriginNodeRemoval, DeleteOriginCallMove,
	DeleteOriginCSharpPartial, DeleteOriginEFCore, DeleteOriginExternalCalls, DeleteOriginFamilyGate,
	DeleteOriginGRPC, DeleteOriginIsolation, DeleteOriginTemporal,
}

func deleteOriginID(origin DeleteOrigin) uint8 {
	if i := slices.Index(deleteOrigins[:], origin); i > 0 {
		return uint8(i)
	}
	return 1 // unknown; "none" is diagnostic-only
}

func tierProvenance(t Tier) LinkTags {
	if i := slices.Index(tiers[:], t); i >= 0 {
		return 1 << i
	}
	return 0
}

func (o *Observer) diagnostic(reason, site string, writer Writer, whole Tier, tags LinkTags) ExactDiagnostic {
	d := ExactDiagnostic{Reason: reason, Site: site, Writer: writer, ElapsedNS: o.ElapsedNS(), Tiers: []Tier{}, DeleteOrigin: DeleteOriginNone}
	for i, t := range tiers {
		if tags&(1<<i) != 0 {
			d.Tiers = append(d.Tiers, t)
		}
	}
	slices.Sort(d.Tiers)
	switch len(d.Tiers) {
	case 0:
		d.Tier = "unknown"
		if whole == "observer" {
			d.Tier = whole
		}
	case 1:
		d.Tier = d.Tiers[0]
	default:
		d.Tier = "shared"
	}
	return d
}

func (o *Observer) rememberFailure(reason, site string, w Writer, t Tier, tags LinkTags) {
	if o.exact.failure.Reason == "" {
		o.exact.failure = o.diagnostic(reason, site, w, t, tags)
	}
}

func (o *Observer) failExact(reason, site string, w Writer, t Tier, tags LinkTags) {
	o.rememberFailure(reason, site, w, t, tags)
	o.exact.failed = true
	// Preserve the original report invalidation semantics independently of
	// the richer refusal attribution.
	if t == "" || t == "observer" {
		t = V1
	}
	o.report.Invalid[t] = true
}

// Preserve first-failure provenance only when the relevant row is actually deleted.
func (o *Observer) failLinkExact(reason, site string, w Writer, tags LinkTags, row liveLink) {
	first := o.exact.failure.Reason == ""
	o.failExact(reason, site, w, "", tags)
	if first && row.deleteOrigin != 0 {
		o.exact.failure.DeleteOrigin = deleteOrigins[row.deleteOrigin]
		o.exact.failure.DeleteWriter = writers[row.deleteWriter]
	}
}

func tierBucket(t Tier) int {
	if i := slices.Index(tiers[:], t); i >= 0 {
		return i
	}
	return sharedBucket
}

func (o *Observer) chargeExact(n int, owner, refusalTier Tier, site string, w Writer, tags LinkTags) bool {
	x := o.exact
	if n > x.remaining {
		o.failExact("budget", site, w, refusalTier, tags)
		return false
	}
	x.remaining -= n
	x.highWater = max(x.highWater, DefaultExactBudgetBytes-x.remaining)
	bucket := tierBucket(owner)
	x.live[bucket] += n
	x.peak[bucket] = max(x.peak[bucket], x.live[bucket])
	return true
}

func linkTag(t Tier) LinkTags {
	for i, candidate := range tiers {
		if candidate == t && t != V7 {
			return 1 << i
		}
	}
	return 0
}

func soleLinkTier(tags LinkTags) Tier {
	for i, t := range tiers {
		if t != V7 && tags == 1<<i {
			return t
		}
	}
	return ""
}

// BeginEdges opens a single synchronous chooser/writer turn in the worker.
// A proposal must be consumed by this turn's actual writer, never a later pass.
func BeginEdges() func() {
	o := active.Load()
	if o == nil || o.exact == nil {
		return func() {}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.exact.proposals != nil {
		o.failExact("open_proposals", SiteNestedTurn, WriterObserver, "", 0)
		return func() {}
	}
	o.exact.proposals = make(map[edgeProposal]LinkTags)
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.exact.proposals = nil
		for bucket, n := range o.exact.turnUsed {
			o.exact.remaining += n
			o.exact.live[bucket] -= n
			o.exact.turnUsed[bucket] = 0
		}
	}
}

func siteBytes(s EdgeSite) int { return len(s.From) + len(s.Kind) + len(s.To) + len(s.FilePath) }

func (o *Observer) rememberProposal(d Decision) {
	if o.exact.failed {
		return
	}
	p := edgeProposal{d.Before, d.After}
	flag := linkTag(d.Tier)
	prior, present := o.exact.proposals[p]
	if o.exact.proposals == nil {
		o.failExact("invalid_tier", SiteProposalWithoutTurn, WriterObserver, d.Tier, tierProvenance(d.Tier))
		return
	}
	if flag == 0 {
		o.failExact("invalid_tier", SiteProposalBadTier, WriterObserver, d.Tier, tierProvenance(d.Tier))
		return
	}
	if prior&flag != 0 {
		o.failExact("duplicate_key", SiteRepeatProposal, WriterObserver, d.Tier, flag)
		return
	}
	if !present {
		n := 160 + siteBytes(p.before) + siteBytes(p.after)
		if !o.chargeExact(n, d.Tier, d.Tier, SiteProposalBudget, WriterObserver, flag) {
			return
		}
		// A later tag on this pair must not move the original booking.
		o.exact.turnUsed[tierBucket(d.Tier)] += n
	}
	o.exact.proposals[p] = prior | flag
}

func TakeEdge(before, after *graph.Edge) LinkTags {
	o := active.Load()
	if o == nil || o.exact == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	p := edgeProposal{edgeSite(before), edgeSite(after)}
	tags := o.exact.proposals[p]
	// Keep the key until the turn closes. A repeated same-tier proposal has
	// ambiguous writer identity even if one proposal was already taken.
	if tags&proposalTaken != 0 {
		return 0
	}
	if tags != 0 {
		o.exact.proposals[p] = tags | proposalTaken
	}
	return tags
}

func SavedLink(pendingKey []byte) LinkTags {
	o := active.Load()
	if o == nil || o.exact == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.exact.links[string(pendingKey)].tags
}

// DeleteLink observes an actual committed deletion. Legacy SetLink(nil) has
// unknown provenance. Repeated deletion cannot replace the original cause.
func DeleteLink(pendingKey []byte, origin DeleteOrigin, source ...Writer) {
	setLink(pendingKey, nil, 0, origin, source)
}

func SetLink(pendingKey, raw []byte, tags LinkTags, source ...Writer) {
	setLink(pendingKey, raw, tags, DeleteOriginUnknown, source)
}

func setLink(pendingKey, raw []byte, tags LinkTags, origin DeleteOrigin, source []Writer) {
	o := active.Load()
	if o == nil || o.exact == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.exact.checkedWriter(WriterPending, source)
	if o.exact.failed {
		return
	}
	key := string(pendingKey)
	old, tracked := o.exact.links[key]
	if tracked {
		// After Relations selects a primary row, no pending mutation has a
		// proved publication rule.
		if old.selectedKey != "" {
			o.failLinkExact("invalid_tier", SiteSetAfterSelect, w, old.tags, old)
			return
		}
		if raw == nil {
			if old.deleteOrigin != 0 {
				return
			}
			// Retain the charged key and the actual deletion provenance, not
			// the live digest or attribution.
			o.exact.links[key] = liveLink{tombstoned: true, tombstoneTags: old.tags, deleteOrigin: deleteOriginID(origin), deleteWriter: uint8(slices.Index(writers[:], w))}
			return
		}
		if tags == 0 {
			// Only a currently deleted sole-V2 policy revert can be replaced
			// by an independent untagged writer. The new row has no V2 tag.
			if deleteOrigins[old.deleteOrigin] == DeleteOriginPolicyRevert && old.tombstoneTags == linkTag(V2) &&
				old.tags == 0 && w != writers[old.deleteWriter] &&
				(len(source) == 0 || len(source) == 1 && slices.Contains(writers[:], source[0])) {
				o.exact.links[key] = liveLink{reasserted: true, digest: sha256.Sum256(raw)}
				o.exact.v2Reasserted[w]++
				return
			}
			provenance := old.tags
			if provenance == 0 {
				provenance = old.tombstoneTags
			}
			o.exact.links[key] = liveLink{tombstoned: old.tombstoned, tombstoneTags: old.tombstoneTags, deleteOrigin: old.deleteOrigin, deleteWriter: old.deleteWriter}
			o.failLinkExact("invalid_tier", SiteUntaggedOverwrite, w, provenance, old)
			return
		}
	} else if raw == nil || tags == 0 || !o.chargeExact(128+len(key), soleLinkTier(tags), "", SitePendingKeyBudget, w, tags) {
		return
	}
	// Retain historical tags for the existing planned-successor check, but
	// clear actual deletion provenance on every accepted tagged put.
	o.exact.links[key] = liveLink{tags: tags, digest: sha256.Sum256(raw), tombstoned: old.tombstoned, tombstoneTags: old.tombstoneTags}
}

// CheckLinkSuccessor is for an accepted planned write with a proved predecessor.
// A tombstone alone cannot recognize a move to another key. An untagged
// successor with the same target may still consume the earlier fallback.
func CheckLinkSuccessor(oldKey, newKey []byte, sameTarget bool, tags LinkTags, source ...Writer) {
	o := active.Load()
	if o == nil || o.exact == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.exact.checkedWriter(WriterCallMoves, source)
	if o.exact.failed || !sameTarget || tags != 0 || string(oldKey) == string(newKey) {
		return
	}
	if old := o.exact.links[string(oldKey)]; old.tombstoned {
		o.failLinkExact("invalid_tier", SiteTombstoneSuccessor, w, old.tombstoneTags, old)
	}
}

func SelectLink(pendingKey, publishedKey, raw []byte, source ...Writer) {
	o := active.Load()
	if o == nil || o.exact == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.exact.checkedWriter(WriterRelations, source)
	if o.exact.failed {
		return
	}
	key := string(pendingKey)
	row, ok := o.exact.links[key]
	if !ok {
		return
	}
	switch {
	case row.tags == 0 && !row.reasserted:
		o.failLinkExact("invalid_tier", SiteSelectUntagged, w, row.tombstoneTags, row)
		return
	case row.selectedKey != "":
		o.failExact("duplicate_key", SiteRepeatSelection, w, "", row.tags)
		return
	case row.digest != sha256.Sum256(raw):
		o.failExact("digest_conflict", SiteSelectionDigest, w, "", row.tags)
		return
	case len(publishedKey) == 0:
		o.failExact("unselected_key", SiteEmptySelectedKey, w, "", row.tags)
		return
	}
	if !o.chargeExact(len(publishedKey), soleLinkTier(row.tags), "", SiteSelectedKeyBudget, w, row.tags) {
		return
	}
	row.selectedKey = string(publishedKey)
	o.exact.links[key] = row
}

func AcceptFields(publishedKey, raw []byte, decisions []FieldSite) {
	o := active.Load()
	if o == nil || o.exact == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.exact.checkedWriter(WriterContracts, nil)
	if len(decisions) == 0 || o.exact.failed {
		return
	}
	key := string(publishedKey)
	switch {
	case len(key) == 0:
		o.failExact("unselected_key", SiteEmptyFieldKey, WriterContracts, V7, tierProvenance(V7))
		return
	case len(raw) == 0:
		o.failExact("invalid_tier", SiteEmptyFieldPayload, WriterContracts, V7, tierProvenance(V7))
		return
	case o.exact.fields[key].decisions != nil:
		o.failExact("duplicate_key", SiteRepeatFieldKey, WriterContracts, V7, tierProvenance(V7))
		return
	}
	if !o.chargeExact(128+len(key), V7, V7, SiteFieldKeyBudget, WriterContracts, tierProvenance(V7)) {
		return
	}
	for _, d := range decisions {
		if !o.chargeExact(128+len(d.Repo)+len(d.FilePath)+len(d.SymbolID)+len(d.Name)+
			len(d.ContractID)+len(d.Field)+len(d.TypeID), V7, V7, SiteFieldSiteBudget, WriterContracts, tierProvenance(V7)) {
			return
		}
	}
	o.exact.fields[key] = fieldRow{digest: sha256.Sum256(raw), decisions: append([]FieldSite(nil), decisions...)}
}

// ExactRows is read after worker success and before Stop. The qualification
// flag also requires every still-tagged link to reach the FullProfile seal.
func (o *Observer) ExactRows() ([]PublishedRow, bool) {
	if o.exact == nil {
		return nil, false
	}
	rows, diagnostic := o.InspectExactRows()
	return rows, diagnostic.Reason == ""
}

// InspectExactRows inspects an observer from StartExact. Inspection alone
// never makes a repairable condition permanent.
func (o *Observer) InspectExactRows() ([]PublishedRow, ExactDiagnostic) {
	o.mu.Lock()
	defer o.mu.Unlock()
	x := o.exact
	d := x.failure
	if d.DeleteOrigin == "" {
		d.DeleteOrigin = DeleteOriginNone
	}
	d.Tiers = slices.Clone(d.Tiers)
	d.ExactCapacity = ExactCapacity{
		HighWaterBytes:           x.highWater,
		BudgetBytes:              DefaultExactBudgetBytes,
		TierHighWaterBytes:       make(map[Tier]int, len(tiers)),
		SharedHighWaterBytes:     x.peak[sharedBucket],
		CheckedWritesByWriter:    maps.Clone(x.checkedWrites),
		EvaluatedWritesByWriter:  maps.Clone(x.evaluatedWrites),
		AfterLatchWritesByWriter: maps.Clone(x.afterLatchWrites),
		V2ReassertedByWriter:     maps.Clone(x.v2Reasserted),
	}
	for i, t := range tiers {
		d.TierHighWaterBytes[t] = x.peak[i]
	}
	if d.Reason != "" {
		return nil, d
	}
	refuse := func(reason, site string, whole Tier, tags LinkTags) ([]PublishedRow, ExactDiagnostic) {
		failure := o.diagnostic(reason, site, WriterObserver, whole, tags)
		failure.ExactCapacity = d.ExactCapacity
		return nil, failure
	}
	if x.proposals != nil {
		return refuse("open_proposals", SiteOpenTurn, "", 0)
	}
	if reason, t := o.report.coverageRefusal(); reason != "" {
		switch reason {
		case "not_finished":
			return refuse(reason, SiteWorkerNotFinished, "observer", 0)
		case "invalid_tier":
			return refuse(reason, SiteCoverageInvalid, "", tierProvenance(t))
		default:
			return refuse(reason, SiteCoverageIncomplete, "", tierProvenance(t))
		}
	}
	rows := make(map[string]PublishedRow, len(x.links)+len(x.fields))
	reassertedKeys := make(map[string]bool)
	for _, pending := range slices.Sorted(maps.Keys(x.links)) {
		link := x.links[pending]
		if link.tags == 0 && !link.reasserted {
			continue
		}
		key := link.selectedKey
		if key == "" {
			return refuse("unselected_key", SiteUnselectedLink, "", link.tags)
		}
		if rows[key].Key != "" {
			tags := link.tags
			for _, t := range rows[key].Links {
				tags |= tierProvenance(t)
			}
			return refuse("duplicate_key", SiteDuplicateSelectedKey, "", tags)
		}
		row := PublishedRow{Key: hex.EncodeToString([]byte(key)), SHA256: hex.EncodeToString(link.digest[:])}
		for _, t := range tiers {
			if link.tags&linkTag(t) != 0 {
				row.Links = append(row.Links, t)
			}
		}
		rows[key] = row
		if link.reasserted {
			reassertedKeys[key] = true
		}
	}
	for _, key := range slices.Sorted(maps.Keys(x.fields)) {
		field := x.fields[key]
		digest := hex.EncodeToString(field.digest[:])
		row, ok := rows[key]
		if !ok {
			row = PublishedRow{Key: hex.EncodeToString([]byte(key)), SHA256: digest}
		} else if row.SHA256 != digest {
			tags := tierProvenance(V7)
			for _, t := range row.Links {
				tags |= tierProvenance(t)
			}
			return refuse("digest_conflict", SiteFieldLinkDigest, "", tags)
		}
		row.Fields = append([]FieldSite(nil), field.decisions...)
		rows[key] = row
	}
	out := make([]PublishedRow, 0, len(rows))
	for key, row := range rows {
		// Reasserted untagged rows are checked above but carry no chooser claim.
		if !reassertedKeys[key] || len(row.Fields) != 0 {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, d
}
