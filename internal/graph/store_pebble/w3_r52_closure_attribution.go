// R52 disposable CI instrumentation. Do not copy to a Product branch.
package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

const (
	r52ClosureEnv        = "W3_R52_ATTRIBUTION"
	r52ClosureFieldLimit = 4096
	r52ClosureRowLimit   = 8192
	r52ClosureByteLimit  = 2 << 20
	r52ClosureHitPrefix  = "R52_CLOSURE_HIT "
	r52ClosureEndPrefix  = "R52_CLOSURE_SUMMARY "
)

var r52ClosureRoutes = [...]string{"name", "path", "pass", "guard"}

type r52ClosureTriple struct {
	File      string `json:"file"`
	Supported string `json:"supported"`
	Deferred  string `json:"deferred"`
}

type r52ClosureHit struct {
	Route string `json:"route"`
	Token string `json:"token"`
	r52ClosureTriple
}

type r52ClosureAttribution struct {
	rows      bytes.Buffer
	counts    [4]uint64
	triples   map[r52ClosureTriple]struct{}
	reason    string
	v4Origins uint64
}

func r52ClosureAttributionFromEnv() *r52ClosureAttribution {
	if os.Getenv(r52ClosureEnv) != "1" {
		return nil
	}
	return &r52ClosureAttribution{triples: make(map[r52ClosureTriple]struct{})}
}

func (a *r52ClosureAttribution) hit(kind RebuildRelationClosure, token []byte, triple r52ClosureTriple) {
	if a.reason != "" {
		return
	}
	for _, field := range []string{string(token), triple.File, triple.Supported, triple.Deferred} {
		if field == "" || len(field) > r52ClosureFieldLimit || !utf8.ValidString(field) {
			a.reason = "missing, overlong, or non-UTF-8 join field"
			return
		}
	}
	if a.counts[0]+a.counts[1]+a.counts[2]+a.counts[3] >= r52ClosureRowLimit {
		a.reason = "join row cap exceeded"
		return
	}
	i := int(kind - RebuildRelationName)
	row, err := json.Marshal(r52ClosureHit{r52ClosureRoutes[i], string(token), triple})
	if err != nil || a.rows.Len()+len(row)+1 > r52ClosureByteLimit {
		a.reason = "join encoding failed or byte cap exceeded"
		return
	}
	a.rows.Write(row)
	a.rows.WriteByte('\n')
	a.counts[i]++
	a.triples[triple] = struct{}{}
}

// noteV4Origin records original projectors for the one unresolved v3 pair.
// The ordinary join stream and checksum do not include these diagnostics.
func (a *r52ClosureAttribution) noteV4Origin(node *graph.Node, edge *graph.Edge) {
	a.v4Origins++
	if a.v4Origins == 65 {
		fmt.Fprintln(os.Stderr, "R52_V4_ORIGIN truncated: more than 64 origins")
	}
	if a.v4Origins > 64 {
		return
	}
	if node != nil {
		fmt.Fprintf(os.Stderr, "R52_V4_ORIGIN node=%q name=%q kind=%q file=%q line=%d meta_keys=%q\n",
			node.ID, node.Name, node.Kind, node.FilePath, node.StartLine, slices.Sorted(maps.Keys(node.Meta)))
	}
	if edge != nil {
		via, _ := edge.Meta["via"].(string)
		fmt.Fprintf(os.Stderr, "R52_V4_ORIGIN from=%q to=%q kind=%q file=%q line=%d via=%q meta_keys=%q\n",
			edge.From, edge.To, edge.Kind, edge.FilePath, edge.Line, via, slices.Sorted(maps.Keys(edge.Meta)))
	}
}

func (a *r52ClosureAttribution) writeResult(stats RebuildRelationClosureStats, markErr error) {
	if a == nil {
		return
	}
	if err := a.emit(os.Stderr, stats, markErr); err != nil {
		fmt.Fprintf(os.Stderr, "%s{\"complete\":false,\"reason\":\"log write failed\"}\n", r52ClosureEndPrefix)
	}
}

func (a *r52ClosureAttribution) emit(w io.Writer, stats RebuildRelationClosureStats, markErr error) error {
	want := [4]uint64{stats.Name, stats.Path, stats.Pass, stats.GuardReexport}
	reason := a.reason
	if markErr != nil {
		reason = "closure did not complete"
	} else if reason == "" && a.counts != want {
		reason = "join totals differ from closure stats"
	}
	summary := struct {
		Complete bool              `json:"complete"`
		Reason   string            `json:"reason,omitempty"`
		ByRoute  map[string]uint64 `json:"hits_by_route"`
		Rows     uint64            `json:"rows"`
		Triples  int               `json:"triples"`
		Bytes    int               `json:"bytes"`
		SHA256   string            `json:"sha256,omitempty"`
	}{Complete: reason == "", Reason: reason, ByRoute: make(map[string]uint64, len(r52ClosureRoutes))}
	for i, route := range r52ClosureRoutes {
		summary.ByRoute[route] = want[i]
	}
	if summary.Complete {
		for line := range bytes.Lines(a.rows.Bytes()) {
			if _, err := fmt.Fprintf(w, "%s%s", r52ClosureHitPrefix, line); err != nil {
				return err
			}
		}
		summary.Rows = a.counts[0] + a.counts[1] + a.counts[2] + a.counts[3]
		summary.Triples = len(a.triples)
		summary.Bytes = a.rows.Len()
		summary.SHA256 = fmt.Sprintf("%x", sha256.Sum256(a.rows.Bytes()))
	}
	if _, err := fmt.Fprint(w, r52ClosureEndPrefix); err != nil {
		return err
	}
	return json.NewEncoder(w).Encode(summary)
}
