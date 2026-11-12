//go:build darwin || linux

package store_pebble

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestCooperativeCopyYieldsToQueuedSealAndAttachment(t *testing.T) {
	for _, operation := range []string{"seal", "attachment"} {
		t.Run(operation, func(t *testing.T) {
			c := newCatalog(t)
			var queued func() error
			if operation == "seal" {
				b := startBuild(t, c, requestFor(c, "queued-seal", "V1"), "Queued")
				queued = func() error { _, err := c.Seal(t.Context(), b); return err }
			} else {
				s, physical, work := contractCore(t, c, "R", "actor", "one")
				target := contractTarget(t, c, s, physical, []graph.ContractWork{work}, "queued-attachment")
				queued = func() error {
					_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 1)
					return err
				}
			}
			to, dest := copyDestination(t, c, "copy")
			c.primary.AddNode(&graph.Node{ID: "R:a", RepoPrefix: "R"})
			admit := dest.admit
			entered, resume := make(chan struct{}), make(chan struct{})
			dest.admit = func() error {
				close(entered)
				select {
				case <-resume:
					return admit()
				case <-time.After(3 * time.Second):
					return errors.New("admission deadline")
				}
			}
			copied := make(chan error, 1)
			go func() { _, err := c.primary.CopyPayloadGenerationCooperatively(t.Context(), 0, to, "R"); copied <- err }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("copy did not enter")
			}
			done := make(chan error, 1)
			go func() { done <- queued() }()
			deadline := time.Now().Add(3 * time.Second)
			for c.identity.writeMu.waiters.Load() == 0 && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			waiting := c.identity.writeMu.waiters.Load() > 0
			close(resume)
			select {
			case err := <-copied:
				if !errors.Is(err, storage.ErrGenerationCopyYielded) {
					t.Fatal("copy did not yield", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("copy did not finish")
			}
			select {
			case err := <-done:
				checkContract(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("queued operation did not finish")
			}
			dest.admit = admit
			if !waiting || dest.NodeCount() != 0 || dest.Err() != nil {
				t.Fatal("copy did not roll back for actual gate waiter")
			}
			checkContract(t, dest.AddBatchChecked([]*graph.Node{{ID: "R:next", RepoPrefix: "R"}}, nil))
		})
	}
}
