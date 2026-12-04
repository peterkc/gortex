package store_pebble

import (
	"errors"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

// UpgradeBareTypeRefs opens type lookups from proved frozen representatives,
// then applies those answers to proved live records, including hidden siblings.
// Mark a row unproved if an unproved representative could open a real upgrade.
// markHeldName labels the asking scope and returns the held extractors that
// can affect the ref. It supplies no candidate or value to the vote.
func (r *RebuildContractRecords) UpgradeBareTypeRefs(markHeldName func(c contracts.Contract, name string, preferredOnly bool) ([]string, error)) error {
	return r.upgradeBareTypeRefs(markHeldName, goldBufferBytes)
}

func (r *RebuildContractRecords) upgradeBareTypeRefs(markHeldName func(c contracts.Contract, name string, preferredOnly bool) ([]string, error), answerBytes int) (err error) {
	if err := r.ready(); err != nil {
		return err
	}
	prefix, answers := rebuildContractRecordKey('t'), rebuildContractRecordKey('T')
	defer func() {
		err = errors.Join(err,
			r.build.pending.DeleteRange(prefix, prefixEnd(prefix), pebble.NoSync),
			r.build.pending.DeleteRange(answers, prefixEnd(answers), pebble.NoSync))
	}()
	var opened, uncertain bool
	fields := [...]string{"request_type", "response_type"}
	if err := r.VisitRelevantRepresentatives(func(item RebuildContractRecord) error {
		if item.BodyUnproved {
			uncertain = true
			return nil
		}
		for _, field := range fields {
			name, _ := item.Meta[field].(string)
			if name == "" || strings.Contains(name, "::") {
				continue
			}
			if err := r.build.putRebuildScratch(rebuildContractRecordKey('t', name), []byte{1}, goldBufferBytes, "contract bare type"); err != nil {
				return err
			}
			opened = true
		}
		return nil
	}, func(item RebuildContractRecord) bool {
		if item.BodyUnproved {
			return true
		}
		for _, field := range fields {
			name, _ := item.Meta[field].(string)
			if name != "" && !strings.Contains(name, "::") {
				return true
			}
		}
		return false
	}); err != nil || (!opened && !uncertain) {
		return err
	}
	return r.VisitIDs(func(id string) error {
		return r.UpdateByID(id, func(item *RebuildContractRecord) (bool, error) {
			if item.BodyUnproved {
				return false, nil
			}
			// Native revisits the same Meta through ByID, ByRepo, ByFile
			// and, for a symbol-bound record, BySymbol. A full ID stops
			// after one upgrade; a short ID can still be an opened name.
			turns := 3
			if item.SymbolID != "" {
				turns++
			}
			var changed bool
			for _, field := range fields {
				for range turns {
					name, _ := item.Meta[field].(string)
					if name == "" || strings.Contains(name, "::") {
						break
					}
					state, err := rebuildScratchState(r.build.pending, rebuildContractRecordKey('t', name), "invalid contract bare type key")
					if err != nil {
						return false, err
					}
					if state == 0 && !uncertain {
						break
					}
					choice, err := r.bareTypeAnswer(name, item.RepoPrefix, answerBytes)
					if err != nil {
						return false, err
					}
					value := choice.id
					var langs []string
					if markHeldName != nil && !choice.finalMiss {
						langs, err = markHeldName(item.Contract, name, choice.preferredOnly)
						if err != nil {
							return false, err
						}
					}
					if value == "" || value == name {
						break
					}
					if state == 0 {
						item.BodyUnproved = true
						return true, nil
					}
					for _, lang := range langs {
						if !slices.Contains(item.ShapeDependencies[field], lang) {
							if item.ShapeDependencies == nil {
								item.ShapeDependencies = make(map[string][]string)
							}
							item.ShapeDependencies[field] = append(item.ShapeDependencies[field], lang)
						}
					}
					item.Meta[field] = value
					changed = true
				}
			}
			return changed, nil
		})
	})
}

type rebuildBareTypeChoice struct {
	id            string
	finalMiss     bool
	preferredOnly bool
}

type rebuildSavedBareTypeChoice struct {
	rebuildBareTypeChoice
	found bool
}

func readRebuildBareTypeChoice(raw []byte) (rebuildSavedBareTypeChoice, error) {
	d := recordCursor{buf: raw}
	choice := rebuildBareTypeChoice{id: d.str(), finalMiss: d.boolean(), preferredOnly: d.boolean()}
	return rebuildSavedBareTypeChoice{rebuildBareTypeChoice: choice, found: true}, d.finish()
}

// Cache frozen answers, including misses, under the complete name/repo key.
func (r *RebuildContractRecords) bareTypeAnswer(name, repo string, limit int) (rebuildBareTypeChoice, error) {
	key := rebuildContractRecordKey('T', name, repo)
	known, err := pendingGet(r.build.pending, key, readRebuildBareTypeChoice)
	if err != nil || known.found {
		return known.rebuildBareTypeChoice, err
	}
	choice, err := r.bareTypeID(name, repo)
	if err != nil {
		return rebuildBareTypeChoice{}, err
	}
	e := contractFactsEncoder{}
	e.strings(choice.id)
	e.boolean(choice.finalMiss)
	e.boolean(choice.preferredOnly)
	if err := r.build.putRebuildScratch(key, e.buf, limit, "contract bare type answer"); err != nil {
		return rebuildBareTypeChoice{}, err
	}
	return choice, nil
}

func (r *RebuildContractRecords) bareTypeID(name, repo string) (rebuildBareTypeChoice, error) {
	var same, other string
	var sameCount, otherCount int
	err := r.build.RebuildView().VisitNameCandidates(r.ctx, name, nil, func(n *graph.Node) error {
		if n.Kind != graph.KindType {
			return nil
		}
		if repo != "" && strings.HasPrefix(n.ID, repo+"/") {
			same = n.ID
			sameCount = min(sameCount+1, 2)
		} else {
			other = n.ID
			otherCount = min(otherCount+1, 2)
		}
		return nil
	})
	if err != nil {
		return rebuildBareTypeChoice{}, err
	}
	if sameCount == 1 {
		return rebuildBareTypeChoice{id: same, preferredOnly: true}, nil
	}
	if sameCount == 0 && otherCount == 1 {
		return rebuildBareTypeChoice{id: other}, nil
	}
	// An ambiguous tier stays ambiguous. Only a new preferred tier
	// could replace an ambiguous fallback for a repo-prefixed record.
	return rebuildBareTypeChoice{
		finalMiss:     sameCount > 1 || repo == "" && otherCount > 1,
		preferredOnly: otherCount > 1,
	}, nil
}
