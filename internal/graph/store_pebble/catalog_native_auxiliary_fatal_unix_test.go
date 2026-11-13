//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"
	"github.com/zzet/gortex/internal/storage"
)

func TestNativeCatalogAuxiliaryDefaultFatalAndReopen(t *testing.T) {
	if root := os.Getenv("GORTEX_AUX_FATAL_ROOT"); root != "" {
		mode, kind := os.Getenv("GORTEX_AUX_FATAL_MODE"), os.Getenv("GORTEX_AUX_FATAL_KIND")
		var enabled atomic.Bool
		fs := errorfs.Wrap(vfs.Default, errorfs.InjectorFunc(func(op errorfs.Op) error {
			write := kind == "write" && op.Kind == errorfs.OpFileWrite
			sync := kind == "sync" && (op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData || op.Kind == errorfs.OpFileSyncTo)
			if enabled.Load() && strings.HasSuffix(op.Path, ".log") && (write || sync) {
				return errorfs.ErrInjected
			}
			return nil
		}))
		c, err := openCatalog(root, catalogOptions{metadataFS: fs})
		checkContract(t, err)
		if mode == "prior-claim" {
			desire := nativeDesire(t, c)
			nativeDedicatedClaim(t, c, desire, "old", 0)
			checkContract(t, c.Close())
			c, err = openCatalog(root, catalogOptions{metadataFS: fs})
			checkContract(t, err)
			enabled.Store(true)
			_, err = c.ClaimDedicatedBaseBuild(t.Context(), storage.ClaimDedicatedBaseBuildRequest{Desire: desire, AttemptToken: "new"})
		} else {
			id, _, beginErr := c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
			checkContract(t, beginErr)
			if mode == "seal" {
				c.opts.faultHook = func(point string) error {
					if point == "inventory_parent_sync" {
						enabled.Store(true)
					}
					return nil
				}
				attempt := c.generations[id].attempt
				_, err = c.Seal(t.Context(), &baseBuild{Version: attempt.record.Request.Inputs.Version, Operation: attempt.record.Request.Operation, Store: attempt.payload, attempt: attempt})
			} else {
				checkContract(t, c.Close())
				c, err = openCatalog(root, catalogOptions{metadataFS: fs})
				checkContract(t, err)
				enabled.Store(true)
				_, _, err = c.primary.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
			}
		}
		t.Fatalf("default native metadata fatal unexpectedly returned: %v", err)
	}
	for _, mode := range []string{"seal", "prior-payload", "prior-claim"} {
		for _, kind := range []string{"write", "sync"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "store")
				child := exec.Command(os.Args[0], "-test.run=^TestNativeCatalogAuxiliaryDefaultFatalAndReopen$", "-test.count=1")
				child.Env = append(os.Environ(), "GORTEX_AUX_FATAL_ROOT="+root, "GORTEX_AUX_FATAL_MODE="+mode, "GORTEX_AUX_FATAL_KIND="+kind)
				output, err := child.CombinedOutput()
				var exited *exec.ExitError
				if !errors.As(err, &exited) || exited.ExitCode() != 1 || !bytes.Contains(output, []byte("fatal commit error")) || !bytes.Contains(output, []byte("injected error")) {
					t.Fatalf("not the accepted native fatal path: %v %s", err, output)
				}
				c, err := openCatalog(root, catalogOptions{})
				checkContract(t, err)
				defer func() { checkContract(t, c.Close()) }()
				if c.generationHighWater != 1 || len(c.manifest.Routes) != 0 {
					t.Fatal("failed auxiliary write allocated or selected a partial result")
				}
				if old := c.primary.AtGenerationStore(1); old != nil {
					if err := old.(*store).AddBatchChecked(nil, nil); err == nil {
						t.Fatal("fatal restart transferred the abandoned writer")
					}
				}
				if mode == "prior-claim" {
					publication, found, err := c.DedicatedBasePublication(t.Context(), "graph-R")
					checkContract(t, err)
					if !found {
						t.Fatal("fatal restart lost the recorded desire")
					}
					claim, err := c.ClaimDedicatedBaseBuild(t.Context(), storage.ClaimDedicatedBaseBuildRequest{Desire: publication.Desire, AttemptToken: "replacement"})
					checkContract(t, err)
					if claim.GenerationID <= 1 || claim.Status != "allocated" {
						t.Fatal("fatal restart reused the old claim", claim)
					}
				} else {
					id, handle, adopted, err := c.primary.BeginPayloadGenerationStoreWithStatus(t.Context(), fullPayloadRequest())
					checkContract(t, err)
					if id <= 1 || handle == nil || adopted {
						t.Fatal("fatal restart transferred the old payload writer", id, adopted)
					}
				}
			})
		}
	}
}
