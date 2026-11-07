package storetest_test

import (
	"testing"

	"github.com/zzet/gortex/internal/graph/storetest"
	"github.com/zzet/gortex/internal/graph/storetest/backendtest"
)

// TestStorageContract runs the lifecycle and catalog suite on every backend in
// the backend list. A listed backend without an adapter fails.
func TestStorageContract(t *testing.T) {
	for _, name := range storetest.Backends() {
		t.Run(name, func(t *testing.T) {
			backend, ok := backendtest.Lookup(name)
			if !ok {
				t.Fatalf("backend %q is listed but backendtest has no adapter for it", name)
			}
			storetest.RunStorageContract(t, backend, backendtest.Lookup)
		})
	}
}
