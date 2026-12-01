// Package r51order writes focused native fixture observations. It is installed
// only in the disposable focused evidence export.
package r51order

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

const nativePin = "511e5b3c87bcdad2aebbc1df98d5ca69ceb01ec5"
const productPin = "019f9b9cb3d94b32d2b26f96cd4143c39c6b5e8c"

// Arm keeps the candidate order separate from the offered rows and readback.
// Outcome identifies the actual readback winner, optionally with its payload.
type Arm struct {
	Route   string            `json:"route"`
	Input   []json.RawMessage `json:"input"`
	Order   []string          `json:"order"`
	Trace   []json.RawMessage `json:"trace"`
	After   []json.RawMessage `json:"after"`
	Outcome []string          `json:"outcome"`
}

func JSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	require.NoError(t, err)
	return b
}

func EdgeKey(t *testing.T, e *graph.Edge) string {
	t.Helper()
	return string(JSON(t, [5]any{e.From, e.Kind, e.To, e.FilePath, e.Line}))
}

func EdgeRow(t *testing.T, e *graph.Edge) json.RawMessage {
	t.Helper()
	return JSON(t, struct {
		*graph.Edge
		ConfidenceBits uint64         `json:"confidence_bits"`
		Meta           map[string]any `json:"meta"`
	}{e, math.Float64bits(e.Confidence), e.Meta})
}

func Seed(t *testing.T, nodes []*graph.Node, edges []*graph.Edge) []json.RawMessage {
	t.Helper()
	rows := make([]json.RawMessage, 0, len(nodes)+len(edges))
	for _, n := range nodes {
		rows = append(rows, JSON(t, n))
	}
	for _, e := range edges {
		rows = append(rows, EdgeRow(t, e))
	}
	return rows
}

// Record snapshots the actual producer arguments synchronously; Graph can
// mutate an edge pointer after a callback returns.
func Record(t *testing.T, arm *Arm, event string, key, value any) {
	t.Helper()
	arm.Trace = append(arm.Trace, JSON(t, [3]any{event, key, value}))
}

const logPrefix = "R51_ORDER_V1"
const logChunkBytes = 3 << 10
const maxLogWitnessBytes = 32 << 20

func Save(t *testing.T, fixture, order string, arm Arm) {
	t.Helper()
	save(t, fixture, order, arm, func(line string) { t.Log(line) })
}

func save(t *testing.T, fixture, order string, arm Arm, log func(string)) {
	t.Helper()
	out, explicit := os.LookupEnv("R51_ORDER_OUT")
	if !explicit {
		out = t.TempDir()
	}
	require.True(t, filepath.IsAbs(out), "set R51_ORDER_OUT to the owned output directory")
	name := fixture + "-" + order + ".json"
	path := filepath.Join(out, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	encodeErr := json.NewEncoder(f).Encode(struct {
		Schema  string `json:"schema"`
		Native  string `json:"native_commit"`
		Product string `json:"product_commit"`
		Fixture string `json:"fixture"`
		ArmName string `json:"arm"`
		Arm
	}{"r51-focused-order/v1", nativePin, productPin, fixture, order, arm})
	closeErr := f.Close()
	require.NoError(t, encodeErr)
	require.NoError(t, closeErr)
	if explicit {
		return
	}

	// These are the exact closed file bytes, including the encoder's LF.
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.Size() > 0 && info.Size() <= maxLogWitnessBytes, "O log witness byte limit")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	_, writeErr := zipper.Write(raw)
	zipErr := zipper.Close()
	require.NoError(t, writeErr)
	require.NoError(t, zipErr)
	require.True(t, compressed.Len() > 0 && compressed.Len() <= maxLogWitnessBytes, "O log compressed byte limit")
	data := compressed.Bytes()
	digest := sha256.Sum256(raw)
	total := (len(data) + logChunkBytes - 1) / logChunkBytes
	for i := 0; i < total; i++ {
		chunk := data[i*logChunkBytes : min((i+1)*logChunkBytes, len(data))]
		log(fmt.Sprintf("%s %s %x %d/%d %s", logPrefix, name, digest, i+1, total, base64.StdEncoding.EncodeToString(chunk)))
	}
}
