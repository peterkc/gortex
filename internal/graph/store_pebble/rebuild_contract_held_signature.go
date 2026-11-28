package store_pebble

import (
	"context"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

// RebuildHeldCallableSignature reads only checked signature attribution for
// coverage. It must never supply a candidate or answer to the linked graph.
func (v RebuildView) RebuildHeldCallableSignature(ctx context.Context, id, name string, kind graph.NodeKind) (signature, language string, err error) {
	err = v.read(ctx, func(snap *pebble.Snapshot) error {
		if !v.build.rebuildLinksIsolated || (kind != graph.KindFunction && kind != graph.KindMethod) {
			return ErrRebuildLinkIsolation
		}
		n, err := pendingGet(snap, rebuildHoldoutKey('n', pendingNodeKey(id)), func(raw []byte) (*graph.Node, error) {
			d := recordCursor{buf: raw}
			if receipt := d.str(); d.err != nil || receipt == "" {
				return nil, invalid("held callable without receipt")
			}
			return decodeNode(d.buf)
		})
		if err != nil {
			return err
		}
		if n == nil || n.ID != id || n.Name != name || n.Kind != kind {
			return invalid("held callable name or identity differs from capture")
		}
		language, err = rebuildHeldLanguage(snap, id)
		signature, _ = n.Meta["signature"].(string)
		return err
	})
	return signature, language, err
}
