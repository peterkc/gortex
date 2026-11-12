//go:build darwin || linux

package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/storage"
)

func recoveryProcess(t *testing.T, root, mode, point string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCatalogRecoveryProcessHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "GX_RECOVERY_ROOT="+root, "GX_RECOVERY_MODE="+mode, "GX_RECOVERY_POINT="+point)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s/%s process: %v\n%s", mode, point, err, output)
	}
	return string(output)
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
			req := requestFor(c, "recovery-E0", "V0")
			req.Expected.Records = map[string]recordGuard{"tracking": {}, "index": {}}
			b := startBuild(t, c, req, "Before")
			publishBuild(t, c, b, recoveryRecordChanges(b.Version, 1, "Before"))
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
	opts := catalogOptions{}
	if mode == "fallback-interrupt" {
		opts.faultHook = func(name string) error {
			if name == point {
				os.Exit(0)
			}
			return nil
		}
	}
	c, err := openCatalog(root, opts)
	checkContract(t, err)
	if mode == "fallback-interrupt" {
		t.Fatal("fallback fault point was not reached", point)
	}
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
		req := requestFor(c, "recovery-E1", "V1")
		req.Expected.Records = map[string]recordGuard{"tracking": {Revision: 1, Fingerprint: "Before"}, "index": {Revision: 1, Fingerprint: "Before"}}
		b := startBuild(t, c, req, "After")
		candidate, err := c.Seal(t.Context(), b)
		if err == nil {
			var p storage.PreparedPayloadPublication
			p, err = c.Prepare(t.Context(), candidate, recoveryRecordChanges(b.Version, 2, "After"))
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
	if strings.HasPrefix(mode, "orphan-") {
		if mode == "orphan-adopt-interrupt" {
			c.opts.faultHook = func(name string) error {
				if name == point {
					os.Exit(0) // crash without Close, claim release or cleanup
				}
				return nil
			}
		}
		runOrphanRecoveryProcess(t, c, mode)
		if mode == "orphan-adopt-interrupt" {
			t.Fatal("adoption fault point was not reached", point)
		}
		return
	}
	if mode == "fallback" {
		verifyFallbackProcess(t, c, point)
		return
	}
	if mode == "unsealed-selection" {
		verifyUnsealedSelectionProcess(t, c)
		return
	}
	if strings.HasPrefix(mode, "cleanup-journal-") {
		cleanupJournalRecoveryProcess(t, c, mode, point)
		return
	}
	if strings.HasPrefix(mode, "history-gc-") {
		historyGCRecoveryProcess(t, c, mode)
		return
	}
	if strings.HasPrefix(mode, "history-") {
		historyRecoveryProcess(t, c, mode, point)
		return
	}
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
	wantRecords := recoveryRecordChanges(versionRef{Version: version}, 1, want).Records
	if version == "V1" {
		wantRecords = recoveryRecordChanges(versionRef{Version: version}, 2, want).Records
	}
	if !reflect.DeepEqual(c.manifest.Records, wantRecords) {
		t.Fatal("catalog records mixed old and new transition")
	}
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

func recoveryRecordChanges(version versionRef, revision uint64, name string) publicationChanges {
	payload, _ := json.Marshal(struct {
		State  string
		Source string
	}{name, version.Version})
	return publicationChanges{Routes: map[string]versionRef{"checkout-A": version}, Records: map[string]catalogRecord{
		"tracking": {Revision: revision, Fingerprint: name, Value: payload},
		"index":    {Revision: revision, Fingerprint: name, Value: payload},
	}}
}
