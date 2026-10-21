package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

type edgeID struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
	File string `json:"file"`
	Line int    `json:"line"`
}

func identity(e *graph.Edge) edgeID { return edgeID{e.From, e.To, string(e.Kind), e.FilePath, e.Line} }

type overlap struct {
	Reference        int `json:"reference"`
	Candidate        int `json:"candidate"`
	MatchedReference int `json:"matched_reference"`
	MatchedCandidate int `json:"matched_candidate"`
	Missing          int `json:"missing"`
	Extra            int `json:"extra"`
}

type mismatchClass struct {
	Direction     string   `json:"direction"`
	EndpointClass string   `json:"endpoint_class"`
	Kind          string   `json:"kind"`
	Origin        string   `json:"origin"`
	Count         int      `json:"count"`
	Examples      []edgeID `json:"examples"`
}

type comparison struct {
	Nodes           overlap             `json:"nodes"`
	NodeKinds       map[string]*overlap `json:"node_kinds"`
	NodeExamples    map[string][]string `json:"node_examples"`
	Edges           overlap             `json:"edges"`
	EdgeKinds       map[string]*overlap `json:"edge_kinds"`
	EdgeOrigins     map[string]*overlap `json:"edge_origins"`
	EdgeClasses     map[string]*overlap `json:"edge_classes"`
	OriginChanges   map[string]int      `json:"origin_changes"`
	MismatchClasses []*mismatchClass    `json:"mismatch_classes"`
	Metrics         metrics             `json:"metrics"`
}

func bucket(m map[string]*overlap, k string) *overlap {
	if m[k] == nil {
		m[k] = new(overlap)
	}
	return m[k]
}

func compare(reference, linked string) error {
	start := time.Now()
	if err := outputPath(linked + ".comparison.json"); err != nil {
		return err
	}
	a, err := readArtifact(linked)
	if err != nil {
		return err
	}
	db, err := readReference(reference)
	if err != nil {
		return err
	}
	defer db.Close()
	c := comparison{NodeKinds: map[string]*overlap{}, NodeExamples: map[string][]string{}, EdgeKinds: map[string]*overlap{}, EdgeOrigins: map[string]*overlap{}, EdgeClasses: map[string]*overlap{}, OriginChanges: map[string]int{}}
	files := nodeFiles(a.Nodes)
	candidateNodes := make(map[string]string, len(a.Nodes))
	for _, n := range a.Nodes {
		candidateNodes[n.ID] = string(n.Kind)
	}
	referenceNodes := make(map[string]string)
	rows, err := db.Query("SELECT id,file_path,kind FROM nodes WHERE view_gen=0")
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, path, kind string
		if err := rows.Scan(&id, &path, &kind); err != nil {
			rows.Close()
			return err
		}
		referenceNodes[id] = kind
		files[id] = path
		c.Nodes.Reference++
		b := bucket(c.NodeKinds, kind)
		b.Reference++
		if _, ok := candidateNodes[id]; ok {
			c.Nodes.MatchedReference++
			b.MatchedReference++
		} else {
			c.Nodes.Missing++
			b.Missing++
			if len(c.NodeExamples["missing"]) < 5 {
				c.NodeExamples["missing"] = append(c.NodeExamples["missing"], id)
			}
		}
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	for id, kind := range candidateNodes {
		c.Nodes.Candidate++
		b := bucket(c.NodeKinds, kind)
		b.Candidate++
		if _, ok := referenceNodes[id]; ok {
			c.Nodes.MatchedCandidate++
			b.MatchedCandidate++
		} else {
			c.Nodes.Extra++
			b.Extra++
			if len(c.NodeExamples["extra"]) < 5 {
				c.NodeExamples["extra"] = append(c.NodeExamples["extra"], id)
			}
		}
	}
	// Both sides use the union of endpoint IDs, preferring the daemon's
	// file path for shared IDs. This keeps same/cross-file buckets comparable.
	candidate := make(map[edgeID]string, len(a.Edges))
	for _, e := range a.Edges {
		candidate[identity(e)] = e.Origin
	}
	referenceEdges := make(map[edgeID]string)
	groups := make(map[string]*mismatchClass)
	recordMismatch := func(direction, class, origin string, id edgeID) {
		k := direction + "|" + class + "|" + id.Kind + "|" + origin
		g := groups[k]
		if g == nil {
			g = &mismatchClass{Direction: direction, EndpointClass: class, Kind: id.Kind, Origin: origin}
			groups[k] = g
		}
		g.Count++
		if len(g.Examples) < 5 {
			g.Examples = append(g.Examples, id)
		}
	}
	rows, err = db.Query("SELECT from_id,to_id,kind,file_path,line,origin FROM edges WHERE view_gen=0")
	if err != nil {
		return err
	}
	for rows.Next() {
		var id edgeID
		var origin string
		if err := rows.Scan(&id.From, &id.To, &id.Kind, &id.File, &id.Line, &origin); err != nil {
			rows.Close()
			return err
		}
		if _, duplicate := referenceEdges[id]; duplicate {
			rows.Close()
			return fmt.Errorf("duplicate reference identity: %+v", id)
		}
		referenceEdges[id] = origin
		class := edgeClass(&graph.Edge{From: id.From, To: id.To}, files)
		bs := []*overlap{&c.Edges, bucket(c.EdgeKinds, id.Kind), bucket(c.EdgeOrigins, origin), bucket(c.EdgeClasses, class)}
		other, matched := candidate[id]
		for _, b := range bs {
			b.Reference++
			if matched {
				b.MatchedReference++
			} else {
				b.Missing++
			}
		}
		if !matched {
			recordMismatch("missing", class, origin, id)
		} else if other != origin {
			c.OriginChanges[origin+" -> "+other]++
		}
	}
	err = rows.Err()
	closeErr = rows.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	for id, origin := range candidate {
		class := edgeClass(&graph.Edge{From: id.From, To: id.To}, files)
		bs := []*overlap{&c.Edges, bucket(c.EdgeKinds, id.Kind), bucket(c.EdgeOrigins, origin), bucket(c.EdgeClasses, class)}
		_, matched := referenceEdges[id]
		for _, b := range bs {
			b.Candidate++
			if matched {
				b.MatchedCandidate++
			} else {
				b.Extra++
			}
		}
		if !matched {
			recordMismatch("extra", class, origin, id)
		}
	}
	for _, g := range groups {
		c.MismatchClasses = append(c.MismatchClasses, g)
	}
	sort.Slice(c.MismatchClasses, func(i, j int) bool {
		x, y := c.MismatchClasses[i], c.MismatchClasses[j]
		if x.Count != y.Count {
			return x.Count > y.Count
		}
		return x.Direction+x.EndpointClass+x.Kind+x.Origin < y.Direction+y.EndpointClass+y.Kind+y.Origin
	})
	c.Metrics, err = finishMetrics("compare", start, map[string]any{"reference_nodes": c.Nodes.Reference, "candidate_nodes": c.Nodes.Candidate, "matched_nodes": c.Nodes.MatchedReference, "reference_edges": c.Edges.Reference, "candidate_edges": c.Edges.Candidate, "matched_edges": c.Edges.MatchedReference, "origin_changes": c.OriginChanges})
	if err != nil {
		return err
	}
	if err := writeJSON(linked+".comparison.json", c); err != nil {
		return err
	}
	b, _ := json.Marshal(c.Metrics)
	fmt.Println(string(b))
	return nil
}
