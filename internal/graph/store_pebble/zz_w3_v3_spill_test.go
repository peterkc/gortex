// D104 positive control for the disposable item 5 Product test package.
package store_pebble

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestW3V3LogicalPositive(t *testing.T) {
	if os.Getenv("W3_OUT") == "" {
		t.Setenv("W3_OUT", os.Getenv("GORTEX_CI_EVIDENCE_DIR"))
	}
	const threshold = 286_721
	ctx := t.Context()
	build := newBuild(t, FullProfile)
	view := build.RebuildView()
	pass, err := v3FixturePass(t, ctx, rebuildCandidateCacheBytes, view, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pass.Close(); err != nil {
			t.Error(err)
		}
	}()

	// Both candidates are written after freezing the empty file. Only a live
	// AllRepos exact-name lookup can see them. Two records cross the page
	// threshold together, but neither does so alone.
	const name = "w3-d104"
	ids := [...]string{"d104-a", "d104-b"}
	payload := strings.Repeat("x", 144<<10)
	for _, id := range ids {
		build.AddNode(&graph.Node{ID: id, Name: name, RepoPrefix: "w3", Meta: map[string]any{"payload": payload}})
	}
	req := LinkRequest{Kind: LinkName, Key: name, AllRepos: true}
	wire, err := appendLinkRequest(nil, req, 0, linkFrameBytes)
	if err != nil {
		t.Fatal(err)
	}
	visits, rawOrderBytes, largestRecord := 0, 0, 0
	stats, err := pass.SelectCandidatePage(ctx, view, []LinkRequest{req}, threshold, func(pos int, n *graph.Node) error {
		if pos != 0 || visits >= len(ids) || n == nil || n.ID != ids[visits] || n.Name != name || n.Meta["payload"] != payload {
			return fmt.Errorf("unexpected D104 live candidate at position %d visit %d", pos, visits)
		}
		raw, err := encodeNode(n)
		if err != nil {
			return err
		}
		orderBytes := len(candidateOrderKey(req, pos, n, uint64(visits))) + len(raw)
		rawOrderBytes += orderBytes
		largestRecord = max(largestRecord, orderBytes)
		visits++
		return nil
	})
	if err != nil {
		t.Fatalf("SelectCandidatePage at %d bytes: %v", threshold, err)
	}
	if visits != len(ids) || stats.ResultRows != visits || stats.ResultBytes != rawOrderBytes ||
		stats.ResultRows > linkResultRows || stats.ResultBytes > linkResultBytes ||
		largestRecord > linkRecordBytes || largestRecord+48 >= threshold {
		t.Fatalf("unbounded or incomplete D104 page: stats=%+v visits=%d visitor bytes=%d max record=%d", stats, visits, rawOrderBytes, largestRecord)
	}
	charged := stats.ResultBytes + 48*stats.ResultRows
	logicalBound := min(stats.ResultRows, 2*charged/threshold+1)
	if charged <= threshold || logicalBound > goldFileCap {
		t.Fatalf("not a cap-safe threshold crossing: charged=%d threshold=%d logical bound=%d", charged, threshold, logicalBound)
	}

	if err := W3ProductRows("v3-d104-logical-positive.ndjson", false, func(enc *json.Encoder) error {
		return enc.Encode(map[string]any{
			"pid":                            os.Getpid(),
			"declared_threshold_bytes":       threshold,
			"pages":                          1,
			"pages_above_threshold":          1,
			"page_requests":                  1,
			"request_wire_bytes":             len(wire),
			"visitor_calls":                  visits,
			"max_charged_page_bytes":         charged,
			"max_page_result_rows":           stats.ResultRows,
			"max_page_result_bytes":          stats.ResultBytes,
			"max_observed_record_bytes":      largestRecord,
			"logical_run_upper_bound_at_max": logicalBound,
			"max_requests":                   LinkPageRequests,
			"max_request_wire_bytes":         linkFrameBytes,
			"max_result_rows":                linkResultRows,
			"max_result_bytes":               linkResultBytes,
			"max_record_bytes":               linkRecordBytes,
			"max_logical_runs":               goldFileCap,
			// The V3 page reader does not write order SSTs. This is not a disk measurement.
			"physical_spill_bytes": 0,
		})
	}); err != nil {
		t.Fatal(err)
	}
}
