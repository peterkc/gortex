package main

import (
	"github.com/zzet/gortex/internal/graph"
	_ "github.com/zzet/gortex/internal/indexer"
	_ "unsafe" // Required by go:linkname below.
)

// Throwaway tool-only adapter. It calls the unchanged indexer pass; no algorithm
// is copied. This is not a supported API and must not become production wiring.
//
//go:linkname nativeCapabilityEdges github.com/zzet/gortex/internal/indexer.synthesizeCapabilityEdges
func nativeCapabilityEdges(g graph.Store) (readsEnv, execProc, fieldAccess int)
