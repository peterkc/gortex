//go:build darwin || linux

package store_pebble

import (
	"testing"

	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/reconcile"
)

var _ indexer.CheckoutCatalog = (*catalog)(nil)
var _ reconcile.Catalog = (*catalog)(nil)
var _ interface{ BackendCatalog() any } = (*store)(nil)

func TestBackendCatalogIsTheSameCompleteNativeCatalog(t *testing.T) {
	var absent *catalog
	if !absent.IsNilMaterializerCatalog() {
		t.Fatal("nil catalog is present")
	}
	var nilStore *store
	if nilStore.BackendCatalog() != nil {
		t.Fatal("nil store boxed a catalog")
	}
	unbound := newBase(t)
	if unbound.BackendCatalog() != nil {
		t.Fatal("unbound store exposed a partial catalog")
	}
	c := newCatalog(t)
	if c.IsNilMaterializerCatalog() {
		t.Fatal("native catalog is nil")
	}
	if c.primary.BackendCatalog() != c {
		t.Fatal("primary lost catalog identity")
	}
	id, h, err := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
	checkContract(t, err)
	if h.(*store).BackendCatalog() != c || c.primary.AtGenerationStore(0).(*store).BackendCatalog() != c {
		t.Fatal("borrowed catalog differs")
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), id, 20))
	if c.primary.AtGenerationStore(id).(*store).BackendCatalog() != c {
		t.Fatal("sealed catalog differs")
	}
}
