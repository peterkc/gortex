// W3 disposable exact-lineage evidence. Never copy to the Product branch.
package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

const w3FallbackLineageLimit = 64 << 20

func w3WriteFallbackLineage(dir string, rows []rebuildfallbackaudit.PublishedRow) (digest string, err error) {
	f, err := os.OpenFile(filepath.Join(dir, "lineage.ndjson"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	hash := sha256.New()
	out := io.MultiWriter(f, hash)
	remaining := w3FallbackLineageLimit
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return "", err
		}
		if len(raw)+1 > remaining {
			return "", errors.New("chooser lineage receipt exceeded its limit")
		}
		remaining -= len(raw) + 1
		if _, err := out.Write(append(raw, '\n')); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
