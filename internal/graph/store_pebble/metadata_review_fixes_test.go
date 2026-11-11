package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestFileReceiptContentUsesPrefixedGraphPath(t *testing.T) {
	s := newBase(t)
	for _, repo := range []string{"", "R", "S"} {
		graphPath := filepath.FromSlash("src/a.go")
		if repo != "" {
			graphPath = repo + "/" + graphPath
		}
		if err := s.SetFileMetas(repo, []graph.FileMetaRow{{FilePath: graphPath, ContentHash: "hash-" + repo, Size: 19}}); err != nil {
			t.Fatal(err)
		}
		if err := s.BulkSetFileMtimes(repo, map[string]int64{"src/a.go": 42}); err != nil {
			t.Fatal(err)
		}
		for _, content := range []bool{false, true} {
			page, err := s.FileReceiptPage(repo, "", "src/a.go", 1, content)
			want := []graph.FileReceipt{{FilePath: "src/a.go", MtimeNS: 42}}
			if content {
				want[0].ContentHash = "hash-" + repo
				want[0].Size = 19
			}
			if err != nil || !reflect.DeepEqual(page, want) {
				t.Fatalf("repo=%q content=%t page=%+v err=%v", repo, content, page, err)
			}
		}
	}
}

func TestCloneSignatureSurvivesUnchangedInputs(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(map[bool]string{false: "node", true: "bulk"}[bulk], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "base")
			s, err := openBase(path)
			if err != nil {
				t.Fatal(err)
			}
			n := &graph.Node{ID: "R:a", Kind: graph.KindFunction, RepoPrefix: "R", Meta: map[string]any{"clone_shingles": []uint64{1, 2}, "clone_tokens": 12}}
			s.AddNode(n)
			if err = s.BulkSetCloneSignatures("R", []graph.CloneCorpusSignatureUpdate{{NodeID: n.ID, Signature: "final"}}); err != nil {
				t.Fatal(err)
			}
			if bulk {
				err = s.BulkSetCloneCorpus("R", []graph.CloneCorpusRow{{NodeID: n.ID, Shingles: []uint64{1, 2}, TokenCount: 12}})
			} else {
				s.AddNode(n)
			}
			if err != nil {
				t.Fatal(err)
			}
			rows, err := s.CloneCorpusPage("R", "", 1)
			if err != nil || len(rows) != 1 || !rows[0].Finalized || rows[0].Signature != "final" || s.GetNode(n.ID).Meta["clone_sig"] != "final" {
				t.Fatalf("unchanged clone=%+v %v", rows, err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = openBase(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			}()
			if s.GetNode(n.ID).Meta["clone_sig"] != "final" {
				t.Fatal("reopen lost signature")
			}
		})
	}
	for _, change := range []string{"shingles", "tokens", "repo", "explicit"} {
		t.Run(change, func(t *testing.T) {
			s := newBase(t)
			if err := s.BulkSetCloneCorpus("R", []graph.CloneCorpusRow{{NodeID: "a", Shingles: []uint64{1}, TokenCount: 12, Signature: "old", Finalized: true}}); err != nil {
				t.Fatal(err)
			}
			row := graph.CloneCorpusRow{NodeID: "a", Shingles: []uint64{1}, TokenCount: 12}
			repo := "R"
			switch change {
			case "shingles":
				row.Shingles = []uint64{2}
			case "tokens":
				row.TokenCount = 13
			case "repo":
				repo = "S"
			case "explicit":
				row.Signature = "new"
				row.Finalized = true
			}
			if err := s.BulkSetCloneCorpus(repo, []graph.CloneCorpusRow{row}); err != nil {
				t.Fatal(err)
			}
			rows, err := s.CloneCorpusPage(repo, "", 1)
			if err != nil || len(rows) != 1 {
				t.Fatal(rows, err)
			}
			if change == "explicit" {
				if rows[0].Signature != "new" || !rows[0].Finalized {
					t.Fatal("explicit signature lost")
				}
			} else if rows[0].Signature != "" || rows[0].Finalized {
				t.Fatal("changed inputs retained signature")
			}
		})
	}
}

func TestInvalidDerivationStampDoesNotWriteOrPoison(t *testing.T) {
	s := newBase(t)
	ctx := context.Background()
	if err := s.WriteDerivationStamps(ctx, map[string]int{"keep": 2}); err != nil {
		t.Fatal(err)
	}
	for _, stamps := range []map[string]int{{"": 1, "new": 3}, {"bad": 0, "new": 3}, {"bad": -1, "new": 3}} {
		if err := s.WriteDerivationStamps(ctx, stamps); !errors.Is(err, storage.ErrDerivationStampInvalid) {
			t.Fatalf("invalid stamps accepted: %v", err)
		}
		got, err := s.DerivationStamps(ctx)
		if err != nil || !reflect.DeepEqual(got, map[string]int{"keep": 2}) || s.Err() != nil {
			t.Fatalf("invalid stamps changed private state: %v %v", got, err)
		}
	}
	if err := s.WriteDerivationStamps(ctx, map[string]int{"valid": 3}); err != nil {
		t.Fatal(err)
	}
}
