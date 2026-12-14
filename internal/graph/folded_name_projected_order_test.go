package graph

import "testing"

func TestFoldedNameLimitUsesProjectedIDForTies(t *testing.T) {
	set := NewFoldedNameCandidateSet("Needle", 1)
	set.AddWithSortID(NodeSearchKey{ID: "a", Name: "Needle", Kind: KindFunction}, "repo/z")
	set.AddWithSortID(NodeSearchKey{ID: "b", Name: "Needle", Kind: KindFunction}, "repo/a")
	if keys := set.Keys(); len(keys) != 1 || keys[0].ID != "b" || !set.More() {
		t.Fatalf("limit should retain the first projected identity and its stored key: %v, more=%v", keys, set.More())
	}
}
