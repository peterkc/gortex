package rebuildfallbackaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// LinkTags is the set of excepted chooser tiers on one accepted edge.
type LinkTags uint16

const (
	// Logical observer-only budgets, not RSS limits.
	DefaultExactBudgetBytes = 32 << 20
	PilotExactBudgetBytes   = 1 << 30

	proposalTaken = LinkTags(1 << 15)
	sharedBucket  = len(tiers)
)

type edgeProposal struct{ before, after EdgeSite }

type liveLink struct {
	tags        LinkTags
	digest      [32]byte
	selectedKey string
	tombstoned  bool
}

type fieldRow struct {
	digest    [32]byte
	decisions []FieldSite
}

type exactLineage struct {
	budget, remaining int
	highWater         int
	live, peak        [sharedBucket + 1]int
	turnUsed          [sharedBucket + 1]int
	reason            string
	refusalTier       Tier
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
	return startExact(consume, DefaultExactBudgetBytes)
}

// StartExactWithBudget admits only the default and the isolated measurement cap.
func StartExactWithBudget(consume func(Decision), budget int) (*Observer, error) {
	if budget != DefaultExactBudgetBytes && budget != PilotExactBudgetBytes {
		return nil, errors.New("unsupported exact fallback budget_bytes")
	}
	return startExact(consume, budget), nil
}

func startExact(consume func(Decision), budget int) *Observer {
	return start(consume, &exactLineage{
		budget:    budget,
		remaining: budget,
		links:     make(map[string]liveLink),
		fields:    make(map[string]fieldRow),
	})
}

func ExactEnabled() bool {
	o := active.Load()
	return o != nil && o.exact != nil
}

// ExactDiagnostic contains no site data or row keys. An empty reason means
// qualification. A refusal without a unique chooser tier has an empty tier.
type ExactDiagnostic struct {
	Reason string `json:"reason"`
	Tier   Tier   `json:"tier"`
	ExactCapacity
}

// ExactCapacity reports independent peaks of successfully booked live bytes.
// Tier and shared peaks need not occur together at the overall peak.
type ExactCapacity struct {
	HighWaterBytes       int          `json:"high_water_bytes"`
	BudgetBytes          int          `json:"budget_bytes"`
	TierHighWaterBytes   map[Tier]int `json:"tier_high_water_bytes"`
	SharedHighWaterBytes int          `json:"shared_high_water_bytes"`
}

func (x *exactLineage) rememberFailure(reason string, t Tier) {
	if x.reason != "" {
		return
	}
	x.reason = reason
	if slices.Contains(tiers[:], t) {
		x.refusalTier = t
	}
}

func (o *Observer) failExact(reason string, t Tier) {
	o.exact.rememberFailure(reason, t)
	o.exact.failed = true
	// The existing report marks shared link/turn failures against V1. Do
	// not claim V1 in the refusal when the failure has no unique tier.
	if t == "" {
		t = V1
	}
	o.report.Invalid[t] = true
}

func tierBucket(t Tier) int {
	if i := slices.Index(tiers[:], t); i >= 0 {
		return i
	}
	return sharedBucket
}

func (o *Observer) chargeExact(n int, owner, refusalTier Tier) bool {
	x := o.exact
	if n > x.remaining {
		o.failExact("budget", refusalTier)
		return false
	}
	x.remaining -= n
	x.highWater = max(x.highWater, x.budget-x.remaining)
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
		o.failExact("open_proposals", "")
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
	if o.exact.proposals == nil || flag == 0 {
		o.failExact("invalid_tier", d.Tier)
		return
	}
	if prior&flag != 0 {
		o.failExact("duplicate_key", d.Tier)
		return
	}
	if !present {
		n := 160 + siteBytes(p.before) + siteBytes(p.after)
		if !o.chargeExact(n, d.Tier, d.Tier) {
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

func SetLink(pendingKey, raw []byte, tags LinkTags) {
	o := active.Load()
	if o == nil || o.exact == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.exact.failed {
		return
	}
	key := string(pendingKey)
	old, tracked := o.exact.links[key]
	if tracked {
		// After Relations selects a primary row, no pending mutation has a
		// proved publication rule.
		if old.selectedKey != "" {
			o.failExact("invalid_tier", "")
			return
		}
		if raw == nil {
			// Planned writers can delete first and recreate later. Keep the
			// charged key but not its live attribution.
			o.exact.links[key] = liveLink{tombstoned: true}
			return
		}
		if tags == 0 {
			o.exact.links[key] = liveLink{tombstoned: old.tombstoned}
			o.failExact("invalid_tier", "")
			return
		}
	} else if raw == nil || tags == 0 || !o.chargeExact(128+len(key), soleLinkTier(tags), "") {
		return
	}
	o.exact.links[key] = liveLink{tags: tags, digest: sha256.Sum256(raw), tombstoned: old.tombstoned}
}

// CheckLinkSuccessor is for an accepted planned write with a proved predecessor.
// A tombstone alone cannot recognize a move to another key. An untagged
// successor with the same target may still consume the earlier fallback.
func CheckLinkSuccessor(oldKey, newKey []byte, sameTarget bool, tags LinkTags) {
	o := active.Load()
	if o == nil || o.exact == nil || !sameTarget || tags != 0 || string(oldKey) == string(newKey) {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.exact.links[string(oldKey)].tombstoned {
		o.failExact("invalid_tier", "")
	}
}

func SelectLink(pendingKey, publishedKey, raw []byte) {
	o := active.Load()
	if o == nil || o.exact == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.exact.failed {
		return
	}
	key := string(pendingKey)
	row, ok := o.exact.links[key]
	if !ok {
		return
	}
	switch {
	case row.tags == 0:
		o.failExact("invalid_tier", "")
		return
	case row.selectedKey != "":
		o.failExact("duplicate_key", "")
		return
	case row.digest != sha256.Sum256(raw):
		o.failExact("digest_conflict", "")
		return
	case len(publishedKey) == 0:
		o.failExact("unselected_key", "")
		return
	}
	if !o.chargeExact(len(publishedKey), soleLinkTier(row.tags), "") {
		return
	}
	row.selectedKey = string(publishedKey)
	o.exact.links[key] = row
}

func AcceptFields(publishedKey, raw []byte, decisions []FieldSite) {
	o := active.Load()
	if o == nil || o.exact == nil || len(decisions) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.exact.failed {
		return
	}
	key := string(publishedKey)
	switch {
	case len(key) == 0:
		o.failExact("unselected_key", V7)
		return
	case len(raw) == 0:
		o.failExact("invalid_tier", V7)
		return
	case o.exact.fields[key].decisions != nil:
		o.failExact("duplicate_key", V7)
		return
	}
	if !o.chargeExact(128+len(key), V7, V7) {
		return
	}
	for _, d := range decisions {
		if !o.chargeExact(128+len(d.Repo)+len(d.FilePath)+len(d.SymbolID)+len(d.Name)+
			len(d.ContractID)+len(d.Field)+len(d.TypeID), V7, V7) {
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
	d := ExactDiagnostic{
		Reason: x.reason,
		Tier:   x.refusalTier,
		ExactCapacity: ExactCapacity{
			HighWaterBytes:       x.highWater,
			BudgetBytes:          x.budget,
			TierHighWaterBytes:   make(map[Tier]int, len(tiers)),
			SharedHighWaterBytes: x.peak[sharedBucket],
		},
	}
	for i, t := range tiers {
		d.TierHighWaterBytes[t] = x.peak[i]
	}
	if d.Reason != "" {
		return nil, d
	}
	refuse := func(reason string, t Tier) ([]PublishedRow, ExactDiagnostic) {
		d.Reason, d.Tier = reason, t
		return nil, d
	}
	if x.proposals != nil {
		return refuse("open_proposals", "")
	}
	if reason, t := o.report.coverageRefusal(); reason != "" {
		return refuse(reason, t)
	}
	rows := make(map[string]PublishedRow, len(x.links)+len(x.fields))
	for _, link := range x.links {
		if link.tags == 0 {
			continue
		}
		key := link.selectedKey
		if key == "" {
			return refuse("unselected_key", soleLinkTier(link.tags))
		}
		if rows[key].Key != "" {
			return refuse("duplicate_key", "")
		}
		row := PublishedRow{Key: hex.EncodeToString([]byte(key)), SHA256: hex.EncodeToString(link.digest[:])}
		for _, t := range tiers {
			if link.tags&linkTag(t) != 0 {
				row.Links = append(row.Links, t)
			}
		}
		rows[key] = row
	}
	for key, field := range x.fields {
		digest := hex.EncodeToString(field.digest[:])
		row, ok := rows[key]
		if !ok {
			row = PublishedRow{Key: hex.EncodeToString([]byte(key)), SHA256: digest}
		} else if row.SHA256 != digest {
			return refuse("digest_conflict", "")
		}
		row.Fields = append([]FieldSite(nil), field.decisions...)
		rows[key] = row
	}
	out := make([]PublishedRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, d
}
