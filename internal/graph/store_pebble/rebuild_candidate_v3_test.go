package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

type v3TraceRow struct {
	call, pos, ordinal int
	payload            [32]byte
}

// The H98 subprocess includes its random private partition path and child
// process-exit detail in the wrapping error. Compare the owning stage and
// original logical error, not these deliberately absent v3 IPC details.
func v3ErrorClass(err error) string {
	if err == nil {
		return ""
	}
	if !errors.Is(err, ErrRebuildLink) {
		return err.Error()
	}
	for _, text := range []string{"candidate result exceeds link record or page bound", "merged candidate page exceeds row or byte bound", "candidate order exceeds link record or page bound", "pebble order exceeds 1024 sorted runs", "link request page exceeds wire byte bound", "candidate record exceeds 16777216 bytes", "fixture reducer refusal"} {
		if strings.Contains(err.Error(), text) {
			return text
		}
	}
	return err.Error()
}
func v3FixturePass(t *testing.T, ctx context.Context, budget int64, view RebuildView, nodes []*graph.Node) (*RebuildLink, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return StartRebuildLink(ctx, RebuildLinkOptions{Binary: exe, WorkerArgs: []string{"-test.run=^TestRebuildLinkChild$", "--", "ordinary"}, ScratchParent: t.TempDir(), Partitions: 1, SpillBytes: 1 << 20, V3Budget: budget, V3LiveReuse: true, V3View: view}, func(yield func(*graph.Node) error) error {
		for _, n := range nodes {
			if err := yield(n); err != nil {
				return err
			}
		}
		return nil
	})
}
func v3TraceCall(ctx context.Context, p *RebuildLink, view RebuildView, call int, reqs []LinkRequest, spill int, refuse bool) (trace []v3TraceRow, seen []string, stats CandidatePageStats, err error) {
	obs := &CandidatePageObservation{Trace: func(pos, ordinal int, payload [32]byte) {
		trace = append(trace, v3TraceRow{call, pos, ordinal, payload})
	}}
	stats, err = p.SelectCandidatePageObserved(ctx, view, reqs, spill, func(_ int, n *graph.Node) error {
		seen = append(seen, n.ID)
		if refuse {
			return errors.New("fixture reducer refusal")
		}
		return nil
	}, obs)
	return
}
func v3CompareCall(t *testing.T, ctx context.Context, h, v *RebuildLink, view RebuildView, call int, reqs []LinkRequest, spill int, refuse bool, wantErr string) ([]string, CandidatePageStats) {
	t.Helper()
	a, ids, hs, he := v3TraceCall(ctx, h, view, call, reqs, spill, refuse)
	b, vids, vs, ve := v3TraceCall(ctx, v, view, call, reqs, spill, refuse)
	if v3ErrorClass(he) != wantErr || v3ErrorClass(ve) != wantErr {
		t.Fatalf("H98=%v v3=%v want %q", he, ve, wantErr)
	}
	if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(ids, vids) {
		i := 0
		for i < min(len(a), len(b)) && a[i] == b[i] {
			i++
		}
		t.Fatalf("ordered traces differ at %d: H98=%d v3=%d", i, len(a), len(b))
	}
	if hs.ResultRows != vs.ResultRows || hs.ResultBytes != vs.ResultBytes {
		t.Fatalf("logical counts H98=%+v v3=%+v", hs, vs)
	}
	if wantErr != "" && wantErr != "fixture reducer refusal" && len(a) != 0 {
		t.Fatal("visitor ran before staged limit checks")
	}
	return ids, hs
}
func v3FixturePair(t *testing.T, view RebuildView, nodes []*graph.Node, budget int64) (context.Context, *RebuildLink, *RebuildLink) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	h, err := v3FixturePass(t, ctx, 0, view, nodes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	v, err := v3FixturePass(t, ctx, budget, view, nodes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	return ctx, h, v
}

// Given two repositories, mixed/empty languages and duplicate occurrences,
// native order is independent of source order and of language request order.
// A checked miss has no visits. A live wildcard must reorder z/go vs a/python.
func TestRebuildV3ExactOrderAndLive(t *testing.T) {
	a := &graph.Node{ID: "z", Name: "N", QualName: "q.N", RepoPrefix: "r", Language: "go"}
	b := &graph.Node{ID: "a", Name: "N", QualName: "q.N", RepoPrefix: "r", Language: "python"}
	c := &graph.Node{ID: "0", Name: "N", QualName: "q.N", RepoPrefix: "s", Language: ""}
	d := &graph.Node{ID: "e", Name: "N", QualName: "q.N", RepoPrefix: "r", Language: ""}
	dup := *a
	dup.Meta = map[string]any{"occurrence": 2}
	nodes := []*graph.Node{a, c, b, d, &dup}
	build := newBuild(t, FullProfile)
	build.AddBatch([]*graph.Node{a, b, c, d}, nil)
	view := build.RebuildView()
	ctx, h, v := v3FixturePair(t, view, nodes, 512<<20)
	requests := []LinkRequest{
		{Kind: LinkQualName, Key: "q.N", AllRepos: true},
		{Kind: LinkQualName, Key: "q.N", RepoPrefix: "r", Languages: []string{"go"}},
		{Kind: LinkName, Key: "N", RepoPrefix: "r", Languages: []string{"python", "go", "", "go"}},
		{Kind: LinkName, Key: "N", RepoPrefix: "r"},
		{Kind: LinkName, Key: "missing", RepoPrefix: "r"},
		{Kind: LinkName, Key: "N", AllRepos: true},
		{Kind: LinkName, Key: "N", AllRepos: true, Languages: []string{"python", "go", ""}},
	}
	// One multi-position fixture also proves positions and duplicate ordinals.
	ids, _ := v3CompareCall(t, ctx, h, v, view, 0, requests, 1<<20, false, "")
	want := []string{"0", "a", "e", "z", "z", "z", "z", "e", "z", "z", "a", "a", "e", "z", "z", "a", "e", "z", "0", "e", "z", "a", "0"}
	if !slices.Equal(ids, want) {
		t.Fatalf("native order %v want %v", ids, want)
	}
	// This write must be visible on the next live page, but not in frozen Q.
	if err := v.V3ResetPage(); err != nil {
		t.Fatal(err)
	}
	changed := *b
	changed.Name = "Changed"
	build.AddNode(&changed)
	// H98 admission still reads the current scratch index after a node write.
	// The immutable candidate payload stream stays frozen on both routes.
	changedReq := LinkRequest{Kind: LinkName, Key: "N", RepoPrefix: "r", Languages: []string{"python"}}
	oldCharge, err := view.ChargeCandidateRequest(ctx, changedReq)
	if err != nil {
		t.Fatal(err)
	}
	newCharge, err := v.ChargeCandidateRequest(ctx, view, changedReq)
	if err != nil || newCharge != oldCharge || oldCharge.Rows != 0 {
		t.Fatalf("fresh admission H98=%+v v3=%+v %v", oldCharge, newCharge, err)
	}

	ids, _ = v3CompareCall(t, ctx, h, v, view, 1, []LinkRequest{{Kind: LinkName, Key: "N", AllRepos: true}, {Kind: LinkName, Key: "Changed", AllRepos: true}, requests[0]}, 1<<20, false, "")
	if want := []string{"e", "z", "0", "a", "0", "a", "e", "z", "z"}; !slices.Equal(ids, want) {
		t.Fatalf("fresh live %v want %v", ids, want)
	}
	if stats := v.V3Stats(); stats.WildcardReorders == 0 || stats.Misses != 1 {
		t.Fatalf("missing wildcard/miss telemetry %+v", stats)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

// Given JSON-extension metadata whose second encoding differs and a valid
// scratch index with an ID-only unsized entry, both remain scalar-admissible.
func TestRebuildV3UnstableUnsized(t *testing.T) {
	n := &graph.Node{ID: "a", Name: "N", QualName: "q.N", RepoPrefix: "r", Meta: map[string]any{"score": json.Number("7")}}
	raw, err := encodeNode(n)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeNode(raw)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := encodeNode(decoded)
	if err != nil || bytes.Equal(raw, canonical) {
		t.Fatalf("not an unstable fixture: %v", err)
	}
	build := newBuild(t, FullProfile)
	build.AddNode(n)
	view := build.RebuildView()
	if err := build.pending.Set(rebuildCandidateKey(nameRebuildScoped, n), []byte(n.ID), pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	ctx, h, v := v3FixturePair(t, view, []*graph.Node{n}, 512<<20)
	req := LinkRequest{Kind: LinkName, Key: "N", RepoPrefix: "r"}
	hc, err := view.ChargeCandidateRequest(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	vc, err := v.ChargeCandidateRequest(ctx, view, req)
	if err != nil || !hc.Oversize || !vc.Oversize || hc.Rows != vc.Rows || hc.Bytes != vc.Bytes {
		t.Fatalf("H98=%+v v3=%+v %v", hc, vc, err)
	}
	v3CompareCall(t, ctx, h, v, view, 0, []LinkRequest{req, {Kind: LinkQualName, Key: "q.N", AllRepos: true}}, 1<<20, false, "")
}

// A deliberately tiny retained budget forces eviction and re-read between the
// stage-check walk and the delivery walk inside one complete scalar call.
func TestRebuildV3EvictionWithinCall(t *testing.T) {
	nodes := make([]*graph.Node, 0, 240)
	for i := range 240 {
		nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%04d", i), Name: "N", RepoPrefix: "r", Meta: map[string]any{"value": strings.Repeat("p", 2048)}})
	}
	ctx, h, v := v3FixturePair(t, RebuildView{}, nodes, 512<<10)
	v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{{Kind: LinkName, Key: "N", RepoPrefix: "r"}}, 1<<20, false, "")
	st := v.V3Stats()
	if st.Cache.Evictions == 0 || st.Cache.Reloads == 0 {
		t.Fatalf("expected eviction and reload, %+v", st.Cache)
	}
	if err := v.Close(); err != nil {
		t.Fatal(err)
	}
}

// Construct a canonical payload with the requested order-record byte size.
func v3SizedNode(t *testing.T, id, name string, want int) *graph.Node {
	t.Helper()
	n := &graph.Node{ID: id, Name: name, RepoPrefix: "r", Meta: map[string]any{"p": ""}}
	req := LinkRequest{Kind: LinkName, Key: name, RepoPrefix: "r"}
	payload := 0
	for range 6 {
		n.Meta["p"] = strings.Repeat("x", payload)
		raw, err := encodeNode(n)
		if err != nil {
			t.Fatal(err)
		}
		delta := want - len(raw) - len(candidateOrderKey(req, 0, n, 0))
		if delta == 0 {
			return n
		}
		payload += delta
		if payload < 0 {
			t.Fatal("negative fixture padding")
		}
	}
	t.Fatal("failed to construct exact record bytes")
	return nil
}
func TestRebuildV3LogicalRecordAndByteLimits(t *testing.T) {
	t.Run("record-build-over", func(t *testing.T) {
		n := &graph.Node{ID: "a", Name: "N", Meta: map[string]any{"p": strings.Repeat("x", linkRecordBytes)}}
		ctx := t.Context()
		for _, budget := range []int64{0, 512 << 20} {
			p, err := v3FixturePass(t, ctx, budget, RebuildView{}, []*graph.Node{n})
			if p != nil {
				_ = p.Close()
			}
			if v3ErrorClass(err) != "candidate record exceeds 16777216 bytes" {
				t.Fatalf("budget=%d err=%v", budget, err)
			}
		}
	})
	t.Run("long-id-at-limit", func(t *testing.T) {
		n := v3SizedNode(t, strings.Repeat("x", (linkRecordBytes/2)-512), "N", linkRecordBytes)
		ctx, h, v := v3FixturePair(t, RebuildView{}, []*graph.Node{n}, 512<<20)
		_, st := v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{{Kind: LinkName, Key: "N", RepoPrefix: "r"}}, 1<<20, false, "")
		if st.ResultBytes != linkRecordBytes {
			t.Fatal(st)
		}
	})
	t.Run("long-id-over-limit", func(t *testing.T) {
		n := v3SizedNode(t, strings.Repeat("x", (linkRecordBytes/2)-512), "N", linkRecordBytes+1)
		ctx, h, v := v3FixturePair(t, RebuildView{}, []*graph.Node{n}, 512<<20)
		v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{{Kind: LinkName, Key: "N", RepoPrefix: "r"}}, 1<<20, false, "candidate order exceeds link record or page bound")
	})
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("bytes-over=%t", over), func(t *testing.T) {
			n := v3SizedNode(t, "a", "N", linkResultBytes/16)
			other := &graph.Node{ID: "b", Name: "Y", RepoPrefix: "r"}
			ctx, h, v := v3FixturePair(t, RebuildView{}, []*graph.Node{n, other}, 512<<20)
			req := LinkRequest{Kind: LinkName, Key: "N", RepoPrefix: "r"}
			reqs := make([]LinkRequest, 16)
			for i := range reqs {
				reqs[i] = req
			}
			want := ""
			if over {
				reqs = append(reqs, LinkRequest{Kind: LinkName, Key: "Y", RepoPrefix: "r"})
				want = "candidate order exceeds link record or page bound"
			}
			_, st := v3CompareCall(t, ctx, h, v, RebuildView{}, 0, reqs, 1<<20, false, want)
			if !over && st.ResultBytes != linkResultBytes {
				t.Fatal(st)
			}
		})
	}
}

func TestRebuildV3LogicalRowAndRunLimits(t *testing.T) {
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("rows-over=%t", over), func(t *testing.T) {
			rows := 64
			if over {
				rows++
			}
			nodes := make([]*graph.Node, 0, rows)
			for i := range rows {
				nodes = append(nodes, &graph.Node{ID: fmt.Sprint(i), Name: "N", RepoPrefix: "r"})
			}
			reqs := make([]LinkRequest, LinkPageRequests)
			for i := range reqs {
				reqs[i] = LinkRequest{Kind: LinkName, Key: "N", RepoPrefix: "r"}
			}
			ctx, h, v := v3FixturePair(t, RebuildView{}, nodes, 512<<20)
			want := ""
			if over {
				want = "candidate result exceeds link record or page bound"
			}
			_, st := v3CompareCall(t, ctx, h, v, RebuildView{}, 0, reqs, 1<<20, false, want)
			if !over && st.ResultRows != linkResultRows {
				t.Fatal(st)
			}
		})
	}
	for _, over := range []bool{false, true} {
		t.Run(fmt.Sprintf("runs-over=%t", over), func(t *testing.T) {
			rows := goldFileCap
			if over {
				rows++
			}
			nodes := make([]*graph.Node, 0, rows)
			for i := range rows {
				nodes = append(nodes, &graph.Node{ID: fmt.Sprintf("%04d", rows-i), Name: "N", RepoPrefix: "r"})
			}
			ctx, h, v := v3FixturePair(t, RebuildView{}, nodes, 512<<20)
			want := ""
			if over {
				want = "pebble order exceeds 1024 sorted runs"
			}
			v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{{Kind: LinkName, Key: "N", RepoPrefix: "r"}}, 1, over, want)
		})
	}
}

// H96 type-batch aggregate wire refusal must precede a scalar-admissible
// request or reducer failure; each admitted singleton remains a checked miss.
func TestRebuildV3WireAndReducerPrecedence(t *testing.T) {
	ctx, h, v := v3FixturePair(t, RebuildView{}, []*graph.Node{{ID: "a", Name: "N"}}, 512<<20)
	req := LinkRequest{Kind: LinkName, Key: strings.Repeat("q", linkFrameBytes/2)}
	v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{req}, 1<<20, false, "")
	v3CompareCall(t, ctx, h, v, RebuildView{}, 1, []LinkRequest{req, req}, 1<<20, true, "link request page exceeds wire byte bound")
	ctx, h, v = v3FixturePair(t, RebuildView{}, []*graph.Node{{ID: "a", Name: "N"}}, 512<<20)
	v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{{Kind: LinkName, Key: "N"}}, 1<<20, true, "fixture reducer refusal")
}

func TestRebuildV3ExceptionalMapStream(t *testing.T) {
	m := map[string]any{}
	for i := range 897 {
		m[fmt.Sprint(i)] = true
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	nodes := []*graph.Node{{ID: "a", Name: "N", Meta: map[string]any{"native": m}}, {ID: "b", Name: "N", Meta: map[string]any{"extension": json.RawMessage(raw)}}, {ID: "c", Name: "N"}}
	ctx, h, v := v3FixturePair(t, RebuildView{}, nodes, 512<<20)
	v3CompareCall(t, ctx, h, v, RebuildView{}, 0, []LinkRequest{{Kind: LinkName, Key: "N"}}, 1<<20, false, "")
	st := v.V3Stats()
	if st.Cache.UnboundedLoads == 0 || st.Cache.UnboundedBytes == 0 {
		t.Fatalf("exceptional rows were not streamed: %+v", st.Cache)
	}
}
