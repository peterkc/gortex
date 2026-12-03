package languages

import (
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"strings"
	"testing"
)

func TestGoTypeQualifierEvidence(t *testing.T) {
	for _, qualifier := range []string{"item.", ""} {
		t.Run(qualifier, func(t *testing.T) {
			src := strings.ReplaceAll(`package p
 import item "example.org/item"
 type S struct { QUALThing }
 type I interface { QUALThing }
 type New QUALThing
 func F(x *QUALThing) []QUALThing {
  _ = QUALThing{}
  var m map[string]QUALThing
  _ = m
  _ = x.(QUALThing)
  return nil
 }
`, "QUAL", qualifier)
			fix := runGoExtract(t, src)
			for _, kind := range []graph.EdgeKind{graph.EdgeComposes, graph.EdgeExtends, graph.EdgeReturns, graph.EdgeTypedAs, graph.EdgeInstantiates, graph.EdgeReferences} {
				count := 0
				for _, e := range fix.edgesByKind[kind] {
					if e.To != "unresolved::Thing" {
						continue
					}
					count++
					got, _ := e.Meta["go_type_qualifier"].(string)
					if got != strings.TrimSuffix(qualifier, ".") {
						t.Errorf("%s:%d qualifier = %q want %q", kind, e.Line, got, strings.TrimSuffix(qualifier, "."))
					}
				}
				require.Positive(t, count, "missing %s", kind)
			}
		})
	}
}

func TestGoReceiveChannelTypeQualifierEvidence(t *testing.T) {
	fix := runGoExtract(t, `package p
import "example.org/item"
func F(ch <-chan item.Thing) <-chan item.Thing { return ch }
`)
	for _, kind := range []graph.EdgeKind{graph.EdgeReturns, graph.EdgeTypedAs} {
		n := 0
		for _, e := range fix.edgesByKind[kind] {
			if e.To == "unresolved::Thing" {
				n++
				require.Equal(t, "item", e.Meta[graph.MetaGoTypeQualifier])
			}
		}
		require.Equal(t, 1, n, "missing %s", kind)
	}
}

func TestGoTypeRefQualifierMatchesTarget(t *testing.T) {
	for _, tc := range []struct{ written, target, qualifier string }{
		{"item.Thing", "Thing", "item"},
		{"*item.Thing", "Thing", "item"},
		{"[]*item.Thing", "Thing", "item"},
		{"[4]*item.Thing", "Thing", "item"},
		{"<-chan item.Thing", "Thing", "item"},
		{"chan<- item.Thing", "Thing", "item"},
		{"chan item.Thing", "", ""},
		{"map[item.Key]item.Thing", "", ""},
		{"func(item.Thing) item.Other", "", ""},
		{"(item.Thing)", "Thing", "item"},
		{"item.Box[other.Thing]", "Box", "item"},
		{"Box[item.Thing]", "Box", ""},
		{"*Thing", "Thing", ""},
		{"[]Thing", "Thing", ""},
		{"chan Thing", "", ""},
		{"map[string]Thing", "", ""},
	} {
		t.Run(tc.written, func(t *testing.T) {
			require.Equal(t, tc.target, canonicalizeGoTypeRef(tc.written))
			require.Equal(t, tc.qualifier, goTypeQualifier(tc.written))
		})
	}
}
