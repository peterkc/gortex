package indexer

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"runtime/metrics"
	"time"

	"github.com/zzet/gortex/internal/graph/store_pebble"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	rebuildD160Part2Entry   = "part2-entry"
	rebuildD160Part2Overlap = "part2-receipt-reload-overlap"
	rebuildD160Part2Exit    = "part2-exit"
	rebuildD160Part3Entry   = "part3-entry"
	rebuildD160Part3Overlap = "part3-registry-router-view-overlap"
	rebuildD160Part3Exit    = "part3-exit"
)

type rebuildD160Charge struct {
	Used uint64 `json:"used_bytes"`
	Peak uint64 `json:"peak_bytes"`
	Cap  uint64 `json:"cap_bytes"`
}

type rebuildD160Key struct{}

// The build goroutine samples at the named cuts, not on a timer. Parts 2 and
// 3 will set their same-cut snapshot callbacks while their charges are live.
type rebuildD160Emitter struct {
	core                   zapcore.Core
	read                   func([]metrics.Sample)
	part2, part3           func() rebuildD160Charge
	input, recipe, profile string
	pid                    int
	seq                    uint64
	part3Contracts         uint64
}

func withRebuildD160(ctx context.Context, witness store_pebble.Witness) context.Context {
	if os.Getenv("GORTEX_REBUILD_D160") != "1" {
		return ctx
	}
	// Use the worker's diagnostic stderr, including test-binary workers
	// whose ordinary diagnostic logger is a no-op.
	core := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(os.Stderr), zap.InfoLevel)
	e := &rebuildD160Emitter{
		core: core, read: metrics.Read, pid: os.Getpid(),
		input: hex.EncodeToString(witness.Input[:]), recipe: hex.EncodeToString(witness.Recipe[:]), profile: string(witness.Profile),
	}
	return store_pebble.WithContractsSealObserver(context.WithValue(ctx, rebuildD160Key{}, e), func(c store_pebble.ContractsSealCut) {
		e.sample("part4-"+c.Name, &c)
	})
}

func rebuildD160FromContext(ctx context.Context) *rebuildD160Emitter {
	e, _ := ctx.Value(rebuildD160Key{}).(*rebuildD160Emitter)
	return e
}

func (e *rebuildD160Emitter) sample(cut string, contracts *store_pebble.ContractsSealCut) {
	if e == nil {
		return
	}
	samples := [1]metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	e.read(samples[:])
	e.seq++
	charges := make(map[string]rebuildD160Charge, 3)
	if e.part2 != nil {
		charges["part2"] = e.part2()
	}
	if e.part3 != nil {
		charges["part3"] = e.part3()
	}
	if contracts != nil {
		charges["part4"] = rebuildD160Charge{Used: contracts.UsedBytes, Peak: contracts.PeakBytes, Cap: contracts.CapBytes}
	}
	fields := []zap.Field{
		zap.String("cut", cut), zap.Uint64("seq", e.seq), zap.Int("worker_pid", e.pid),
		zap.String("witness_input", e.input), zap.String("witness_recipe", e.recipe), zap.String("profile", e.profile),
		zap.Any("stages", charges),
	}
	if cut == rebuildD160Part3Exit && e.part3 != nil {
		fields = append(fields, zap.Uint64("part3_contracts", e.part3Contracts))
	}
	if contracts != nil {
		fields = append(fields, zap.Dict("sst_live", zap.Uint64("writers", contracts.Writers), zap.Uint64("iterators", contracts.Iterators)))
		if contracts.Decode != nil {
			fields = append(fields, zap.Any("decode_live", contracts.Decode))
		}
		if contracts.Receipt != nil {
			fields = append(fields, zap.Any("contracts_sst", contracts.Receipt))
		}
	}
	if value := samples[0].Value; value.Kind() == metrics.KindUint64 {
		fields = append(fields, zap.Uint64("heap_objects_bytes", value.Uint64()))
	} else {
		fields = append(fields, zap.String("sample_error", "invalid_metric_kind"))
	}
	// The switch already enables these receipt events. Write without log
	// sampling so a fast sequence of cuts cannot silently drop records.
	entry := zapcore.Entry{Level: zapcore.InfoLevel, Time: time.Now(), Message: "rebuild D160 heap cut"}
	if err := e.core.Write(entry, fields); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "write rebuild D160 heap cut: %v\n", err)
	}
}
