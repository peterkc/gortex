//go:build darwin || linux

package store_pebble

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
)

func TestPrivatePayloadUsesNoSync(t *testing.T) {
	c := newCatalog(t)
	req := requestFor(c, "private-options", "V1")
	b := startBuild(t, c, req, "Private")
	payload := b.Store.(*store)
	if payload.writeOptions == nil || payload.writeOptions.GetSync() {
		t.Fatal("private build payload must use explicit NoSync write options")
	}
	if !c.primary.writeOptions.GetSync() {
		t.Fatal("private build changed primary write durability")
	}
	checkContract(t, payload.AddBatchChecked([]*graph.Node{node("R:a", "Updated", "a.go", "R", "go", graph.KindFunction)}, nil))
	replay, err := c.Begin(t.Context(), req)
	checkContract(t, err)
	if replay.Store != b.Store || replay.Store.(*store).writeOptions.GetSync() {
		t.Fatal("same-process replay replaced the private writer or its options")
	}
	sealed := sealBuild(t, c, b)
	reopened, err := openBase(filepath.Join(c.root, "objects", sealed.reference.Seal, "graph"))
	checkContract(t, err)
	defer func() { checkContract(t, reopened.Close()) }()
	updated := reopened.GetNode("R:a")
	if !reopened.writeOptions.GetSync() || updated == nil || updated.Name != "Updated" {
		t.Fatal("sealed base lost its default durability or updated payload")
	}
}

func TestPrivatePayloadCrashBeforeSealHelper(t *testing.T) {
	root := os.Getenv("GX_PRIVATE_LOSS_ROOT")
	if root == "" {
		return
	}
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	b, err := c.Begin(t.Context(), requestFor(c, "lost-private", "V1"))
	checkContract(t, err)
	payload := b.Store.(*store)
	if payload.writeOptions == nil || payload.writeOptions.GetSync() {
		t.Fatal("loss fixture requires an unsynced private writer")
	}
	// Keep the initial synced format revision in an SST. Only the later
	// unsynced payload is in the new WAL that the parent will truncate.
	checkContract(t, payload.db.Flush())
	checkContract(t, payload.AddBatchChecked([]*graph.Node{node("R:lost", "Lost", "lost.go", "R", "go", graph.KindFunction)}, nil))
	if payload.GetNode("R:lost") == nil {
		t.Fatal("private payload write did not complete before exit")
	}
	// No Close: model process loss before Seal without flushing the payload.
	os.Exit(0)
}

func TestPrivatePayloadLostUnsyncedWritesRefuseRestart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	executable, err := os.Executable()
	checkContract(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "-test.run=^TestPrivatePayloadCrashBeforeSealHelper$")
	command.Env = append(os.Environ(), "GX_PRIVATE_LOSS_ROOT="+root)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("child: %v %s", err, output)
	}
	private := filepath.Join(root, "builds", digest([]byte("lost-private")), "private")
	entries, err := os.ReadDir(private)
	checkContract(t, err)
	var logs []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".log") {
			logs = append(logs, entry.Name())
		}
	}
	if len(logs) == 0 {
		t.Fatal("loss fixture has no private WAL")
	}
	checkContract(t, os.Truncate(filepath.Join(private, logs[len(logs)-1]), 0))
	// Prove actual loss, rather than assuming that process exit loses writes.
	lost, err := openBase(private)
	checkContract(t, err)
	if lost.GetNode("R:lost") != nil {
		checkContract(t, lost.Close())
		t.Fatal("truncated WAL did not lose the unsynced payload")
	}
	checkContract(t, lost.Close())
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	defer func() { checkContract(t, c.Close()) }()
	var previous attemptRecord
	_, err = c.readMetadata("attempt", digest([]byte("lost-private")), &previous)
	checkContract(t, err)
	before := catalogState(t, c)
	b, err := c.Begin(t.Context(), previous.Request)
	wantKind(t, err, staleOwner)
	if b != nil {
		t.Fatal("prior incarnation transferred its private writer")
	}
	if handle, err := c.primary.AtManagedGenerationStore(previous.Generation); handle != nil || err == nil {
		t.Fatal("lost unsealed payload became a managed graph", handle, err)
	}
	if pin, err := c.Open(context.Background(), "checkout-A"); pin != nil || err == nil {
		t.Fatal("lost unsealed payload became servable", pin, err)
	}
	if catalogState(t, c) != before {
		t.Fatal("refused private payload changed selected state")
	}
	fresh, err := c.Begin(t.Context(), requestFor(c, "fresh-private", "V2"))
	checkContract(t, err)
	if fresh.attempt.record.Generation <= previous.Generation || fresh.Store.GetNode("R:lost") != nil {
		t.Fatal("fresh build reused the prior unsynced private payload")
	}
}
