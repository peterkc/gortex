//go:build darwin || linux

package store_pebble

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"testing"

	"github.com/zzet/gortex/internal/storage"
)

func generationHistoryMetadata(t *testing.T, n int) catalogManifest {
	t.Helper()
	m := emptyManifest()
	m.Epoch = 1
	m.GenerationHighWater = int64(n)
	for i := 1; i <= n; i++ {
		id := int64(i)
		text := strconv.Itoa(i)
		ref := sealedReference{Generation: id, Version: versionRef{Repository: "R", View: "history", Version: text}, Seal: digest([]byte("seal-" + text)), InputDigest: digest([]byte("input-" + text))}
		m.SealedGenerations[id] = ref
		row := storage.ViewGeneration{GenerationID: id, OwnerKind: "dedicated_graph", GenerationKind: "dedicated", GraphID: "detached", CheckoutID: "actor", LayerID: "layer", State: storage.ViewGenerationReady, ConfigHash: "config", ExtractorVersions: "extractors", ResolverVersion: "resolver", DependencyRevision: "deps"}
		checkContract(t, nativeCatalogPut(&m, nativeGenerationKey(id), row))
		withdrawal := producerWithdrawal{Generation: id, Producer: "graph.contracts", PayloadFingerprint: digest([]byte("payload-" + text)), Reason: "withdrawn"}
		checkContract(t, nativeCatalogPut(&m, producerWithdrawalKey(id, withdrawal.Producer), withdrawal))
		m.CleanupFences[versionRef{Repository: "R", View: "retired", Version: text}.key()] = "retired"
	}
	checkContract(t, validateManifest(m))
	return m
}
func TestGenerationHistoryRootSizeDoesNotGrowWithGenerationCount(t *testing.T) {
	sizes := map[int]int{}
	for _, n := range []int{32, 2048} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			c := newCatalog(t)
			m := generationHistoryMetadata(t, n)
			raw, pages, err := marshalCatalogHistory(m)
			checkContract(t, err)
			sizes[n] = len(raw)
			t.Logf("generations=%d root-bytes=%d pages=%d", n, len(raw), len(pages))
			if len(raw) > 4096 {
				t.Fatal("generation history stayed in the root", n, len(raw))
			}
			var wire catalogManifest
			checkContract(t, json.Unmarshal(raw, &wire))
			if len(wire.SealedGenerations) != 0 || len(wire.CleanupFences) != 0 {
				t.Fatal("generation locators/fences stayed inline")
			}
			for key := range wire.Records {
				if historyRecordKey(key) {
					t.Fatal("generation-scoped native row stayed inline", key)
				}
			}
			checkContract(t, c.writeCatalogManifestObjects(".manifest-generation-history", raw, pages))
			_, err = c.loadCatalogHistory(&wire, wire.HistoryRoot)
			checkContract(t, err)
			wire.HistoryRoot = ""
			checkContract(t, validateManifest(wire))
			if !reflect.DeepEqual(m, wire) {
				t.Fatal("generation history did not restore exactly")
			}
		})
	}
	if sizes[2048]-sizes[32] > 2 {
		t.Fatal("root still grows per generation", sizes)
	}
}
