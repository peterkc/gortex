//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestEmptyContractInputCaptureRemainsExact(t *testing.T) {
	for _, captured := range []bool{false, true} {
		t.Run(map[bool]string{false: "unspecified", true: "captured-empty"}[captured], func(t *testing.T) {
			c := newCatalog(t)
			req := requestFor(c, "empty-contract-inputs", "v1")
			_, unspecified, err := captureBuildRequest(req)
			checkContract(t, err)
			if captured {
				req.Inputs.ContractInputs = []graph.ContractInputState{}
			}
			copy, fingerprint, err := captureBuildRequest(req)
			checkContract(t, err)
			if captured && (copy.Inputs.ContractInputs == nil || fingerprint == unspecified) {
				t.Fatal("explicit empty capture lost its identity")
			}
			b := startBuild(t, c, req, "A")
			state := graph.ContractInputState{RepoPrefix: "R", InputVersion: "v1", InputFingerprint: "new", Accepted: true}
			checkContract(t, b.Store.(*store).SetContractInputStateWithWorkContext(context.Background(), nil, state, nil))
			_, err = c.Seal(context.Background(), b)
			if captured && !errors.Is(err, storage.ErrPayloadInputChanged) {
				t.Fatal("captured absence accepted new input", err)
			}
			if !captured && err != nil {
				t.Fatal("unspecified legacy capture changed", err)
			}
		})
	}
}
