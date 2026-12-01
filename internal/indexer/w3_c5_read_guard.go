// W3 C5 read guard, only in the disposable product worker.
package indexer

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/zzet/gortex/internal/parser"
)

var w3C5ParseClosed atomic.Bool

func init() {
	if os.Getenv("W3_PRODUCT_CHILD") == "1" {
		parser.W3C5ParseGuard = func() error { return w3C5AfterParse("ParseFileContext", "") }
	}
}

func w3C5CloseParse() error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	if !w3C5ParseClosed.CompareAndSwap(false, true) {
		return errors.New("W3 C5: duplicate FileGraph source cut")
	}
	return w3ProductAppend("c5-source-cut.ndjson", [2]any{"file_graph", os.Getpid()})
}

func w3C5AfterParse(kind, path string) error {
	if !w3C5ParseClosed.Load() {
		return nil
	}
	return errors.Join(fmt.Errorf("W3 C5: %s called after FileGraph input admission", kind),
		w3ProductAppend("c5-late-read.ndjson", [2]string{kind, path}))
}
