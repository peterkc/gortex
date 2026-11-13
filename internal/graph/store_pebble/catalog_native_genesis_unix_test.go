//go:build darwin || linux

package store_pebble

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/cockroachdb/pebble/v2"
)

func TestNativeCatalogKilledBeforeGenesis(t *testing.T) {
	if root := os.Getenv("GORTEX_EMPTY_GENESIS_ROOT"); root != "" {
		checkContract(t, os.MkdirAll(filepath.Join(root, "catalog"), 0700))
		db, err := pebble.Open(filepath.Join(root, "catalog"), &pebble.Options{})
		checkContract(t, err)
		if os.Getenv("GORTEX_EMPTY_GENESIS_STRAY") == "1" {
			checkContract(t, db.Set([]byte("stray"), []byte("retained"), pebble.Sync))
		}
		// This is the production constructor's engine-created, pre-genesis state.
		// Kill rather than Close: no Gortex header or deferred cleanup can run.
		checkContract(t, syscall.Kill(os.Getpid(), syscall.SIGKILL))
		t.Fatal("SIGKILL returned without ending the process")
	}
	for _, kind := range []string{"empty", "stray", "retained external"} {
		t.Run(kind, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "store")
			child := exec.Command(os.Args[0], "-test.run=^TestNativeCatalogKilledBeforeGenesis$", "-test.count=1")
			child.Env = append(os.Environ(), "GORTEX_EMPTY_GENESIS_ROOT="+root)
			if kind == "stray" {
				child.Env = append(child.Env, "GORTEX_EMPTY_GENESIS_STRAY=1")
			}
			output, err := child.CombinedOutput()
			if err == nil || child.ProcessState == nil || !child.ProcessState.Sys().(syscall.WaitStatus).Signaled() || child.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child was not killed before genesis: %v %s", err, output)
			}
			before := nativeFixtureState(t, root)
			if kind == "retained external" {
				checkContract(t, os.Mkdir(filepath.Join(root, "primary"), 0700))
				checkContract(t, os.WriteFile(filepath.Join(root, "primary", "retained"), []byte("payload"), 0600))
			}
			c, err := openCatalog(root, catalogOptions{})
			if kind != "empty" {
				if c != nil {
					checkContract(t, c.Close())
				}
				wantKind(t, err, corruptPayload)
				if !reflect.DeepEqual(before, nativeFixtureState(t, root)) {
					t.Fatal("uninitialized nonempty or retained root was reset")
				}
				if kind == "retained external" {
					raw, err := os.ReadFile(filepath.Join(root, "primary", "retained"))
					checkContract(t, err)
					if string(raw) != "payload" {
						t.Fatal("retained external data changed")
					}
				}
				return
			}
			checkContract(t, err)
			defer func() { checkContract(t, c.Close()) }()
			if c.manifest.Epoch != 0 || c.pointer.Active != "" {
				t.Fatal("empty native DB did not initialize E0")
			}
			b, err := c.Begin(t.Context(), requestFor(c, "after-killed-start", "one"))
			checkContract(t, err)
			if b == nil || b.Store == nil || b.attempt.record.Generation != 1 {
				t.Fatal("recovered E0 is not usable")
			}
		})
	}
}
