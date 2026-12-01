// FR-47 observer for a disposable W3 test export, not the product.
package store_pebble

// W3FR47PendingFlushBytes reads the shared pending DB counter. It can include
// prior stages' asynchronous flushes and does not prove a threshold spill.
func (b *BuildStore) W3FR47PendingFlushBytes() uint64 {
	return b.pending.Metrics().Levels[0].TableBytesFlushed
}
