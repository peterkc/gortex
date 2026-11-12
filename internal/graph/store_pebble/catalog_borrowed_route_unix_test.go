//go:build darwin || linux

package store_pebble

import (
	"context"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

func TestBorrowedGenerationHandlesReadCurrentCheckoutRoute(t *testing.T) {
	c := newCatalog(t)
	id, building, err := c.primary.BeginPayloadGenerationStore(t.Context(), storage.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GenerationKind: "dedicated"})
	checkContract(t, err)
	route := nativeRoute(t, c, 0)
	probes := []*store{building.(*store), c.primary.AtGenerationStore(id).(*store), c.primary.AtGenerationStore(0).(*store)}
	reader := func(s *store) {
		t.Helper()
		if s.catalog != c {
			t.Fatal("handle lost catalog identity")
		}
		got, found, err := s.GetCheckoutRoute(t.Context(), route.CheckoutID)
		if err != nil || !found || got != route {
			t.Fatalf("route %+v %v %v want %+v", got, found, err, route)
		}
	}
	for _, s := range probes {
		reader(s)
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 30))
	sealed := c.primary.AtGenerationStore(id).(*store)
	probes = append(probes, sealed)
	route.RouteEpoch++
	checkContract(t, c.UpsertCheckoutRoute(t.Context(), route))
	for _, s := range probes {
		reader(s)
	}
	var nilHandle *store
	if _, _, err := nilHandle.GetCheckoutRoute(context.Background(), route.CheckoutID); err == nil {
		t.Fatal("nil handle succeeded")
	}
	checkContract(t, c.Close())
	if _, _, err := sealed.GetCheckoutRoute(t.Context(), route.CheckoutID); err == nil {
		t.Fatal("closed catalog read succeeded")
	}
}
