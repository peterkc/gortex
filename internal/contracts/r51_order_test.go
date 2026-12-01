package contracts

import (
	"cmp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/r51order"
)

func TestR51OrderRouterRewrite(t *testing.T) {
	const shared, source, last = "http::GET::/api/x", "http::GET::/x", "http::GET::/v2/api/x"
	files := srcMap{
		"a.py": `from fastapi import APIRouter

a = APIRouter(prefix="/api")

@a.get("/x")
def first():
    pass
`,
		"b.py": `from fastapi import APIRouter

b = APIRouter(prefix="/v2")

@b.get("/api/x")
def second():
    pass
`,
	}
	for _, order := range []string{"forward", "reverse"} {
		t.Run(order, func(t *testing.T) {
			arm := r51order.Arm{Route: "native-contract-registry"}
			reg := NewRegistry()
			extractInto(t, reg, files, "", "")
			for _, path := range []string{"a.py", "b.py"} {
				arm.Input = append(arm.Input, r51order.JSON(t, [2]string{path, files[path]}))
			}
			for _, c := range reg.All() {
				arm.Input = append(arm.Input, r51order.JSON(t, c))
			}
			wantOrder, wantLive := []string{shared, source}, []string{shared, last}
			if order == "reverse" {
				wantOrder, wantLive = []string{source, shared}, []string{last}
			}
			w3R51RouterOrder = func(cs []Contract) []Contract {
				slices.SortFunc(cs, func(a, b Contract) int { return cmp.Compare(a.ID, b.ID) })
				if order == "reverse" {
					slices.Reverse(cs)
				}
				return cs
			}
			W3NativeRouterOrder = func(class, event string, key, value any) {
				require.Equal(t, "EI2", class)
				require.Equal(t, "apply", event)
				arm.Order = append(arm.Order, key.(string))
				r51order.Record(t, &arm, event, key, value)
			}
			t.Cleanup(func() { w3R51RouterOrder, W3NativeRouterOrder = nil, nil })
			JoinRouterPrefixes(reg, files.paths(), files.reader())
			require.Equal(t, wantOrder, arm.Order)
			require.Empty(t, reg.ByID(source))
			for _, id := range []string{shared, last} {
				for _, c := range reg.ByID(id) {
					arm.After = append(arm.After, r51order.JSON(t, c))
					arm.Outcome = append(arm.Outcome, c.ID)
					owner := "a.py"
					if id == last {
						owner = "b.py"
					}
					require.Equal(t, owner, c.FilePath)
				}
			}
			require.Equal(t, wantLive, arm.Outcome)
			require.Len(t, reg.All(), len(arm.Outcome))
			r51order.Save(t, "ei2-router", order, arm)
		})
	}
}
