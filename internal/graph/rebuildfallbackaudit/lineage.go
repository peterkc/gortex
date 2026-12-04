package rebuildfallbackaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// LinkTags is the set of excepted chooser tiers on one accepted edge.
type LinkTags uint16

const (
	exactBytes    = 32 << 20 // logical observer-only budget, not an RSS limit
	proposalTaken = LinkTags(1 << 15)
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
	used, remaining int
	failed          bool
	proposals       map[edgeProposal]LinkTags
	links           map[string]liveLink
	fields          map[string]fieldRow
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
	return start(consume, &exactLineage{
		remaining: exactBytes,
		links:     make(map[string]liveLink),
		fields:    make(map[string]fieldRow),
	})
}

func ExactEnabled() bool {
	o := active.Load()
	return o != nil && o.exact != nil
}

func (o *Observer) failExact(t Tier) {
	o.exact.failed = true
	o.report.Invalid[t] = true
}

func (o *Observer) chargeExact(n int, t Tier) bool {
	if n > o.exact.remaining {
		o.failExact(t)
		return false
	}
	o.exact.remaining -= n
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
		o.failExact(V1)
		return func() {}
	}
	o.exact.proposals = make(map[edgeProposal]LinkTags)
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.exact.proposals = nil
		o.exact.remaining += o.exact.used
		o.exact.used = 0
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
	if o.exact.proposals == nil || flag == 0 || prior&flag != 0 {
		o.failExact(d.Tier)
		return
	}
	if !present {
		n := 160 + siteBytes(p.before) + siteBytes(p.after)
		if !o.chargeExact(n, d.Tier) {
			return
		}
		o.exact.used += n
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
			o.failExact(V1)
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
			o.failExact(V1)
			return
		}
	} else if raw == nil || tags == 0 || !o.chargeExact(128+len(key), V1) {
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
		o.failExact(V1)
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
	if row.tags == 0 || row.selectedKey != "" || row.digest != sha256.Sum256(raw) || len(publishedKey) == 0 {
		o.failExact(V1)
		return
	}
	if !o.chargeExact(len(publishedKey), V1) {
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
	if len(key) == 0 || len(raw) == 0 || o.exact.fields[key].decisions != nil {
		o.failExact(V7)
		return
	}
	if !o.chargeExact(128+len(key), V7) {
		return
	}
	for _, d := range decisions {
		if !o.chargeExact(128+len(d.Repo)+len(d.FilePath)+len(d.SymbolID)+len(d.Name)+
			len(d.ContractID)+len(d.Field)+len(d.TypeID), V7) {
			return
		}
	}
	o.exact.fields[key] = fieldRow{digest: sha256.Sum256(raw), decisions: append([]FieldSite(nil), decisions...)}
}

// ExactRows is read after worker success and before Stop. The qualification
// flag also requires every still-tagged link to reach the FullProfile seal.
func (o *Observer) ExactRows() ([]PublishedRow, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	x := o.exact
	if x == nil || x.failed || x.proposals != nil || !o.report.Qualified() {
		return nil, false
	}
	rows := make(map[string]PublishedRow, len(x.links)+len(x.fields))
	for _, link := range x.links {
		if link.tags == 0 {
			continue
		}
		key := link.selectedKey
		if key == "" || rows[key].Key != "" {
			return nil, false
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
			return nil, false
		}
		row.Fields = append([]FieldSite(nil), field.decisions...)
		rows[key] = row
	}
	out := make([]PublishedRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, true
}
