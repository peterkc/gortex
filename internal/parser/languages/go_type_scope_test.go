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
