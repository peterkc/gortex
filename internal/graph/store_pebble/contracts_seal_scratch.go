package store_pebble

import (
	"encoding/binary"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

// reserveSealScratch is for bounded derived keys, not decoded metadata. The
// caller keeps the returned scope through the last use of the scratch.
func reserveSealScratch(b *contractsSealBudget, name string, size uint64) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	if err := b.reserve(name, size); err != nil {
		return nil, err
	}
	return func() { b.release(size) }, nil
}

func sealKeySize(fixed uint64, fields ...string) uint64 {
	for _, field := range fields {
		fixed += uint64(len(field)) + uint64(strings.Count(field, "\x00")) + 2
	}
	return fixed
}

func addSealPendingCount(db *pebble.DB, budget *contractsSealBudget, increment int, fields ...string) error {
	if budget == nil {
		return addPendingCount(db, countKey(fields...), increment)
	}
	n := sealKeySize(1, fields...)
	release, err := reserveSealScratch(budget, "derived count key", n+8)
	if err != nil {
		return err
	}
	defer release()
	key := append(make([]byte, 0, int(n)), familyCount)
	return addPendingCount(db, keyStrings(key, fields...), increment)
}

func (s *sortedRuns) addRevisionCount(revisions int) error {
	if s.budget == nil {
		return s.add(countKey("revisions"), encodeCount(revisions))
	}
	return s.addSized(int(sealKeySize(1, "revisions")), 8, func(r row) {
		appendKeyString(append(r.key[:0], familyCount), "revisions")
		binary.BigEndian.PutUint64(r.value, uint64(revisions))
	})
}

func sealEdgeScratch(e *graph.Edge, repo string) uint64 {
	// Identity, primary, up to four secondaries and claim/owner keys, plus
	// their old and new backing. Each key is at most this escaped width.
	return 24 * sealSliceCapacity(sealKeySize(64, e.From, e.To, string(e.Kind), e.FilePath, e.Origin, repo))
}

// The fixed term covers six witness slice builders (byte family tags bound
// each to 256 entries), plus hashers, counts, endpoint prefixes and cursors.
// Six times old and new rounded slice backing is 393,408 B; the rest of
// 512 KiB covers the fixed objects and small keys.
// Strings in coverage clones are borrowed. Price their serialized copies and
// both old and new encoder backing before any predecessor is opened.
func sealWitnessScratch(w Witness) uint64 {
	n := 256 + 256*43 + 32*uint64(len(w.Dependencies)) + uint64(len(w.Profile))
	for _, f := range w.Unsupported {
		n += 20 + uint64(len(f.Family)) + uint64(len(f.Reason))
	}
	var clone uint64
	if w.Relations != nil {
		for _, lang := range w.Relations.DeferredLanguages {
			n += 10 + uint64(len(lang))
			clone += 16
		}
		for _, pair := range w.Relations.IsolationDependencies {
			n += 20 + uint64(len(pair.SupportedLanguage)) + uint64(len(pair.DeferredLanguage))
			clone += 32
		}
	}
	return 512<<10 + 2*sealSliceCapacity(n) + 2*sealSliceCapacity(clone)
}

// The byte-gram domain fits in 26 bits. Sort and deduplicate packed grams
// instead of allocating a map or an eager batch of ID-bearing keys.
func visitSealNameGrams(name string, visit func(string) error) error {
	grams := make([]uint32, 0, 3*len(name))
	for width := 1; width <= min(3, len(name)); width++ {
		for i := 0; i+width <= len(name); i++ {
			var packed uint32
			for j := range width {
				packed |= uint32(name[i+j]) << (8 * j)
			}
			grams = append(grams, uint32(width)<<24|packed)
		}
	}
	slices.Sort(grams)
	for _, packed := range slices.Compact(grams) {
		buf := [3]byte{byte(packed), byte(packed >> 8), byte(packed >> 16)}
		if err := visit(string(buf[:packed>>24])); err != nil {
			return err
		}
	}
	return nil
}

func visitNodeIndexKeys(n *graph.Node, budget *contractsSealBudget, visit func([]byte) error) error {
	if budget == nil {
		for _, key := range nodeIndexKeys(n) {
			if err := visit(key); err != nil {
				return err
			}
		}
		return nil
	}
	// ToLower can emit up to 4 bytes per source byte. It starts with a
	// Grow(len(name)+4) and can grow again. The gram backing is 3 words
	// per folded byte. Debit both before folding or allocating any gram.
	var gramBytes uint64
	if n.Name != "" {
		width := uint64(len(n.Name))
		gramBytes = 2*sealSliceCapacity(4*width+4) + sealSliceCapacity(48*width)
	}
	release, err := reserveSealScratch(budget, "name grams", gramBytes)
	if err != nil {
		return err
	}
	defer release()
	key := func(prefix []byte, fields ...string) error {
		n := sealKeySize(uint64(len(prefix)), fields...)
		if err := budget.reserve("derived node index key", n); err != nil {
			return err
		}
		defer budget.release(n)
		return visit(keyStrings(append(make([]byte, 0, int(n)), prefix...), fields...))
	}
	if err := visitFixedNodeIndexKeys(n, key); err != nil {
		return err
	}
	return visitSealNameGrams(strings.ToLower(n.Name), func(gram string) error {
		return key([]byte{familyName, nameGram}, gram, n.ID)
	})
}
