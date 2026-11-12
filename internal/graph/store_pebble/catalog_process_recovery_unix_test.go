//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/storage"
)

func recoveryProcess(t *testing.T, root, mode, point string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCatalogRecoveryProcessHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "GX_RECOVERY_ROOT="+root, "GX_RECOVERY_MODE="+mode, "GX_RECOVERY_POINT="+point)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s/%s process: %v\n%s", mode, point, err, output)
	}
}

func TestCatalogFaultsRecoverInNewOwnerProcess(t *testing.T) {
	// This list is copied from the suite-owned pebble expectation, not inferred
	// from the implementation's declaration. A renamed/missing point must fail.
	points := []string{"payload_write", "payload_sync", "seal_write", "seal_sync", "seal_dir_sync", "inventory_rename", "inventory_parent_sync", "manifest_write", "manifest_sync", "manifest_rename", "catalog_dir_sync", "pointer_write", "pointer_sync", "pointer_replace", "pointer_parent_sync"}
	if !slices.Equal(points, baseFaultPoints) {
		t.Fatal("native points differ from suite expectation")
	}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, "recovery-E0", "V0"), "Before")
			publishBuild(t, c, b, changesFor(b.Version))
			root := c.root
			checkContract(t, c.Close())
			recoveryProcess(t, root, "interrupt", point)
			recoveryProcess(t, root, "verify", point)
		})
	}
}

func TestCatalogRecoveryProcessHelper(t *testing.T) {
	root, mode, point := os.Getenv("GX_RECOVERY_ROOT"), os.Getenv("GX_RECOVERY_MODE"), os.Getenv("GX_RECOVERY_POINT")
	if root == "" {
		return
	}
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	if mode == "interrupt" {
		stop := errors.New("interrupted catalog boundary")
		seen := false
		c.opts.faultHook = func(name string) error {
			if name == point {
				seen = true
				return stop
			}
			return nil
		}
		b := startBuild(t, c, requestFor(c, "recovery-E1", "V1"), "After")
		candidate, err := c.Seal(t.Context(), b)
		if err == nil {
			var p storage.PreparedPayloadPublication
			p, err = c.Prepare(t.Context(), candidate, changesFor(b.Version))
			if err == nil {
				err = p.Publish(t.Context(), 2)
			}
		}
		if !seen || !errors.Is(err, stop) {
			t.Fatalf("point not reached: %s %v", point, err)
		}
		if point == "pointer_replace" || point == "pointer_parent_sync" {
			wantKind(t, err, indeterminate)
			_, err = c.Open(t.Context(), "checkout-A")
			wantKind(t, err, indeterminate)
			_, err = c.Begin(t.Context(), requestFor(c, "forbidden", "V2"))
			wantKind(t, err, indeterminate)
		}
		// Deliberately bypass Close and all test cleanup. No descriptor, native DB
		// shutdown or catalog recovery from this owner runs after the fault.
		os.Exit(0)
	}
	defer func() { checkContract(t, c.Close()) }()
	if mode != "verify" {
		t.Fatal("unknown recovery mode", mode)
	}
	want, version := "Before", "V0"
	if point == "pointer_replace" || point == "pointer_parent_sync" {
		want, version = "After", "V1"
	}
	pin, err := c.Open(t.Context(), "checkout-A")
	checkContract(t, err)
	if pin.Version.Version != version || pin.Reader.GetNode("R:a").Name != want || pin.Reader.NodeCount() != 2 || pin.Reader.EdgeCount() != 1 {
		t.Fatal("new owner selected private or mixed publication")
	}
	checkContract(t, pin.Release())
	before := catalogState(t, c)
	req := requestFor(c, "recovery-E1", "V1")
	// The exact original guard belongs to E0, not the recovered pointer.
	var record attemptRecord
	_, err = readJSON(filepath.Join(root, "builds", digest([]byte(req.Operation)), "attempt.json"), &record)
	checkContract(t, err)
	replay, err := c.Begin(t.Context(), record.Request)
	if version == "V1" {
		checkContract(t, err)
		if replay.Store != nil || replay.Completed == nil || replay.Completed.Epoch != 2 {
			t.Fatal("lost reply did not return completed identity")
		}
	} else {
		wantKind(t, err, staleOwner)
	}
	if before != catalogState(t, c) {
		t.Fatal("inspection/replay changed the publication")
	}
	next := startBuild(t, c, requestFor(c, "recovery-E2", "V2"), "Next")
	publishBuild(t, c, next, changesFor(next.Version))
	pin, err = c.Open(t.Context(), "checkout-A")
	checkContract(t, err)
	if pin.Reader.GetNode("R:a").Name != "Next" {
		t.Fatal("next operation did not publish")
	}
	checkContract(t, pin.Release())
	if !reflect.DeepEqual(c.manifest.Routes, map[string]versionRef{"checkout-A": next.Version}) {
		t.Fatal("route set changed unexpectedly")
	}
}
