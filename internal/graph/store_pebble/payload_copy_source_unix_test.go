//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestSourceCopyDamageRollsBackWithoutFailingDestination(t *testing.T) {
	for _, mode := range []string{"whole", "cooperative"} {
		for _, damage := range []string{"short", "unknown", "bare-producer", "undecodable-sidecar", "undecodable-node"} {
			t.Run(mode+"/"+damage, func(t *testing.T) {
				c := newCatalog(t)
				from, source := copyDestination(t, c, "source")
				to, destination := copyDestination(t, c, "destination")
				checkContract(t, source.AddBatchChecked([]*graph.Node{{ID: "R:a", RepoPrefix: "R"}}, nil))
				key, raw := []byte{sidecarPrefix}, []byte(`{}`)
				switch damage {
				case "unknown":
					key = []byte{sidecarPrefix, 255}
				case "bare-producer":
					key = sidecarKey(producerNS)
				case "undecodable-sidecar":
					key = sidecarKey(constantNS, "R", "bad")
					raw = []byte(`{`)
				case "undecodable-node":
					key = numberKey('N', 1)
					raw = []byte("broken node")
				}
				checkContract(t, source.db.Set(key, raw, nil))
				var err error
				if mode == "whole" {
					_, err = c.primary.CopyGenerationPayloadWhole(t.Context(), from, to)
				} else {
					_, err = c.primary.CopyPayloadGenerationCooperatively(t.Context(), from, to, "R")
				}
				if err == nil {
					t.Fatal("damaged source copied successfully")
				}
				if destination.Err() != nil || destination.NodeCount() != 0 || len(sidecarSnapshot(t, destination)) != 0 {
					t.Fatal("source error poisoned or partially wrote destination", destination.Err())
				}
				failure := filepath.Join(c.root, "builds", digest([]byte(c.generations[to].record.Request.Operation)), "failure.json")
				if _, err := os.Stat(failure); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("source error wrote destination failure marker", err)
				}
				checkContract(t, destination.AddBatchChecked([]*graph.Node{{ID: "R:next", RepoPrefix: "R"}}, nil))
				if destination.GetNode("R:next") == nil {
					t.Fatal("destination lost write authority")
				}
			})
		}
	}
}

func TestBareProducerKeysRefuseWithoutPanic(t *testing.T) {
	c := newCatalog(t)
	_, source := copyDestination(t, c, "source")
	_, destination := copyDestination(t, c, "destination")
	checkContract(t, source.db.Set(sidecarKey(producerNS), []byte(`{}`), nil))
	if _, err := source.ProducerStates(); err == nil {
		t.Fatal("producer reader accepted bare key")
	}
	err := source.readContext(t.Context(), func(r baseRows) error { return source.copyProducerWithdrawals(context.Background(), r, destination) })
	if err == nil {
		t.Fatal("producer withdrawal copy accepted bare key")
	}
}
