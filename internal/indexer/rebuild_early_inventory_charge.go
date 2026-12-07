package indexer

import (
	"context"
	"fmt"
	"math"
	"strings"
	"unsafe"

	"github.com/zzet/gortex/internal/contracts"
)

const rebuildEarlyInventoryBytes = 128 << 20

type rebuildEarlyBudget struct {
	ctx              context.Context
	limit, used, peak uint64
	scratch          uint64
}

func (b *rebuildEarlyBudget) reserve(what string, n uint64) error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if n > b.limit-b.used {
		return fmt.Errorf("%w: early contract %s needs %d bytes with %d used (limit %d)", errRebuildContractIDs, what, n, b.used, b.limit)
	}
	b.used += n
	b.peak = max(b.peak, b.used)
	return nil
}

func (b *rebuildEarlyBudget) release(n uint64) {
	if n > b.used {
		panic("early contract inventory underflow")
	}
	b.used -= n
}

// Only one operation borrows this workspace at a time. Keep the largest
// reservation through the registry-overlap sample, not a debit per borrower.
func (b *rebuildEarlyBudget) reserveScratch(what string, n uint64) error {
	if n <= b.scratch {
		return b.ctx.Err()
	}
	if err := b.reserve(what, n-b.scratch); err != nil {
		return err
	}
	b.scratch = n
	return nil
}

func (b *rebuildEarlyBudget) snapshot() rebuildD160Charge {
	return rebuildD160Charge{Used: b.used, Peak: b.peak, Cap: b.limit}
}

func rebuildEarlyStringBytes(ss ...string) uint64 {
	var total uint64
	for _, s := range ss {
		if s != "" {
			total = contracts.RebuildSum(total, uint64(len(s)), 16)
		}
	}
	return total
}

func rebuildEarlyRecordBytes(c contracts.Contract) uint64 {
	_, meta := rebuildEarlyMeta(c.Meta, false)
	return contracts.RebuildSum(rebuildEarlyStringBytes(c.ID, string(c.Type), string(c.Role), c.SymbolID, c.FilePath,
		c.RepoPrefix, c.WorkspaceID, c.ProjectID), meta)
}

func rebuildEarlyDetach(c contracts.Contract) contracts.Contract {
	c.ID, c.SymbolID, c.FilePath = strings.Clone(c.ID), strings.Clone(c.SymbolID), strings.Clone(c.FilePath)
	c.Type, c.Role = contracts.ContractType(strings.Clone(string(c.Type))), contracts.Role(strings.Clone(string(c.Role)))
	c.RepoPrefix, c.WorkspaceID, c.ProjectID = strings.Clone(c.RepoPrefix), strings.Clone(c.WorkspaceID), strings.Clone(c.ProjectID)
	c.Meta, _ = rebuildEarlyMeta(c.Meta, true)
	return c
}

// Walk the typed receipt grammar twice. The measure pass does not copy
// collections. The copy pass prevents a short string from retaining an
// unchecked larger endpoint/receipt backing after the callback returns.
func rebuildEarlyMap[V any](src map[string]V, detach bool, cell func(V, bool) (V, uint64)) (map[string]V, uint64) {
	if src == nil {
		return nil, 0
	}
	out := src
	if detach {
		out = make(map[string]V, len(src))
	}
	n := contracts.RebuildMapBytes[string, V](uint64(len(src)))
	for k, v := range src {
		value, bytes := cell(v, detach)
		n = contracts.RebuildSum(n, rebuildEarlyStringBytes(k), bytes)
		if detach {
			out[strings.Clone(k)] = value
		}
	}
	return out, n
}

func rebuildEarlySlice[T any](src []T, detach bool, cell func(T, bool) (T, uint64)) ([]T, uint64) {
	if src == nil {
		return nil, 0
	}
	out := src
	capacity := cap(src)
	if detach {
		capacity = len(src)
		out = make([]T, len(src))
	}
	var item T
	n := contracts.RebuildSize(uint64(capacity), uint64(unsafe.Sizeof(item)))
	if cell != nil {
		for i, v := range src {
			value, bytes := cell(v, detach)
			n = contracts.RebuildSum(n, bytes)
			if detach {
				out[i] = value
			}
		}
	} else if detach {
		copy(out, src)
	}
	return out, n
}

func rebuildEarlyString(s string, detach bool) (string, uint64) {
	if detach {
		s = strings.Clone(s)
	}
	return s, rebuildEarlyStringBytes(s)
}

func rebuildEarlyMeta(src map[string]any, detach bool) (map[string]any, uint64) {
	return rebuildEarlyMap(src, detach, rebuildEarlyMetaValue)
}

func rebuildEarlyMetaValue(v any, detach bool) (any, uint64) {
	if !detach {
		_, n := rebuildEarlyMetaPayload(v, false)
		return v, contracts.RebuildSum(32, n)
	}
	return rebuildEarlyMetaPayload(v, true)
}

func rebuildEarlyMetaSlice[T any](v any, src []T, detach bool, cell func(T, bool) (T, uint64)) (any, uint64) {
	out, n := rebuildEarlySlice(src, detach, cell)
	if detach {
		return out, n
	}
	return v, n
}

func rebuildEarlyMetaPayload(v any, detach bool) (any, uint64) {
	switch x := v.(type) {
	case nil, bool, int, int64, uint64, float64:
		return v, 0
	case string:
		x, n := rebuildEarlyString(x, detach)
		if detach {
			return x, n
		}
		return v, n
	case []string:
		return rebuildEarlyMetaSlice(v, x, detach, rebuildEarlyString)
	case []int:
		return rebuildEarlyMetaSlice(v, x, detach, nil)
	case []int64:
		return rebuildEarlyMetaSlice(v, x, detach, nil)
	case []uint64:
		return rebuildEarlyMetaSlice(v, x, detach, nil)
	case []bool:
		return rebuildEarlyMetaSlice(v, x, detach, nil)
	case []float64:
		return rebuildEarlyMetaSlice(v, x, detach, nil)
	case []any:
		return rebuildEarlyMetaSlice(v, x, detach, rebuildEarlyMetaValue)
	case map[string]int:
		x, n := rebuildEarlyMap(x, detach, func(i int, _ bool) (int, uint64) { return i, 0 })
		if detach {
			return x, n
		}
		return v, n
	case map[string]string:
		x, n := rebuildEarlyMap(x, detach, rebuildEarlyString)
		if detach {
			return x, n
		}
		return v, n
	case []map[string]string:
		x, n := rebuildEarlySlice(x, detach, func(m map[string]string, detach bool) (map[string]string, uint64) {
			return rebuildEarlyMap(m, detach, rebuildEarlyString)
		})
		if detach {
			return x, n
		}
		return v, n
	case map[string]any:
		x, n := rebuildEarlyMeta(x, detach)
		if detach {
			return x, n
		}
		return v, n
	case []map[string]any:
		x, n := rebuildEarlySlice(x, detach, rebuildEarlyMeta)
		if detach {
			return x, n
		}
		return v, n
	case *contracts.Shape:
		if x == nil {
			return x, 0
		}
		kind, k := rebuildEarlyString(x.Kind, detach)
		fields, f := rebuildEarlySlice(x.Fields, detach, rebuildEarlyShapeField)
		notes, n := rebuildEarlySlice(x.Notes, detach, rebuildEarlyString)
		bytes := contracts.RebuildSum(uint64(unsafe.Sizeof(*x)), k, f, n)
		if detach {
			return &contracts.Shape{Kind: kind, Fields: fields, Notes: notes}, bytes
		}
		return x, bytes
	default:
		// A new receipt tag must acquire a typed price first.
		return v, math.MaxUint64
	}
}

func rebuildEarlyShapeField(f contracts.ShapeField, detach bool) (contracts.ShapeField, uint64) {
	var name, typ, tag, comment uint64
	f.Name, name = rebuildEarlyString(f.Name, detach)
	f.Type, typ = rebuildEarlyString(f.Type, detach)
	f.JSONTag, tag = rebuildEarlyString(f.JSONTag, detach)
	f.Comment, comment = rebuildEarlyString(f.Comment, detach)
	return f, contracts.RebuildSum(name, typ, tag, comment)
}

func rebuildEarlyRouterBytes(f contracts.RouterFacts) uint64 {
	var n uint64
	for _, m := range [...]map[string]string{f.SelfPrefix, f.MountPrefix, f.MountParent, f.ModulePrefix, f.ControllerModule} {
		_, bytes := rebuildEarlyMap(m, false, rebuildEarlyString)
		n = contracts.RebuildSum(n, bytes)
	}
	_, lines := rebuildEarlySlice(f.Lines, false, func(l contracts.RouterLineFacts, _ bool) (contracts.RouterLineFacts, uint64) {
		_, bytes := rebuildEarlyMap(l.Receivers, false, rebuildEarlyString)
		return l, contracts.RebuildSum(bytes, rebuildEarlyStringBytes(l.NestPrefix, l.SpringPrefix, l.RailsPrefix, l.LaravelPrefix, l.VaporPrefix))
	})
	return contracts.RebuildSum(n, lines, rebuildEarlyStringBytes(f.ControllerClass))
}
