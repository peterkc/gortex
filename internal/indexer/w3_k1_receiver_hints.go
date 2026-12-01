// W3 disposable export instrumentation. Never copy to the product branch.
package indexer

import (
	"fmt"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
)

// Keep this allowlist literal. A prefix match would admit unrelated Meta.
var w3K1HintKeys = [...]string{
	"platform_receiver_language",
	"platform_receiver_form",
	"platform_receiver_family",
	"platform_receiver_name",
	"platform_receiver_module",
}

type w3K1Site struct {
	From     string         `json:"from"`
	Kind     graph.EdgeKind `json:"kind"`
	To       string         `json:"to"`
	FilePath string         `json:"file_path"`
	Line     int            `json:"line"`
}

func w3K1SiteOf(e *graph.Edge) w3K1Site {
	return w3K1Site{From: e.From, Kind: e.Kind, To: e.To, FilePath: e.FilePath, Line: e.Line}
}

type w3K1Hint struct {
	Ordinal int `json:"ordinal"` // 1-based position in the full checked Edges slice.
	w3K1Site
	Hints map[string]string `json:"hints"`
}

func w3K1Project(edges []*graph.Edge) ([]w3K1Hint, error) {
	hints := make([]w3K1Hint, 0)
	for i, e := range edges {
		if e.Kind != graph.EdgeCalls {
			continue
		}
		var fields map[string]string
		for _, key := range w3K1HintKeys {
			value, present := e.Meta[key]
			if !present {
				continue
			}
			s, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("receiver hint ordinal %d: %s is not a string", i+1, key)
			}
			// JSON replaces invalid UTF-8 instead of reporting an encoding error.
			if !utf8.ValidString(s) {
				return nil, fmt.Errorf("receiver hint ordinal %d: %s is not valid UTF-8", i+1, key)
			}
			if fields == nil {
				fields = make(map[string]string, len(w3K1HintKeys))
			}
			fields[key] = s
		}
		if len(fields) == 0 {
			continue
		}
		form := fields["platform_receiver_form"]
		if fields["platform_receiver_language"] == "" || form == "" || form == "unknown" ||
			e.From == "" || e.To == "" || e.FilePath == "" || e.Line <= 0 {
			return nil, fmt.Errorf("receiver hint ordinal %d: malformed Call or required hint", i+1)
		}
		if !utf8.ValidString(e.From) || !utf8.ValidString(e.To) || !utf8.ValidString(e.FilePath) {
			return nil, fmt.Errorf("receiver hint ordinal %d: Call key is not valid UTF-8", i+1)
		}
		hints = append(hints, w3K1Hint{Ordinal: i + 1, w3K1Site: w3K1SiteOf(e), Hints: fields})
	}
	return hints, nil
}
