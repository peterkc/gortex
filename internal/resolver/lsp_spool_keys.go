package resolver

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

func lspKeyText(text string) string { return strings.ReplaceAll(text, "\x00", "\x00\xff") + "\x00\x00" }
func lspSiteKey(key deferredLSPWorkKey) string {
	var line [8]byte
	binary.BigEndian.PutUint64(line[:], uint64(int64(key.line))^(uint64(1)<<63))
	return lspKeyText(key.filePath) + string(line[:]) + lspKeyText(key.from) + lspKeyText(string(key.kind))
}
func lspDiskKey(key deferredLSPWorkKey) string { return lspSiteKey(key) + lspKeyText(key.target) }
func parseLSPDiskKey(encoded string) (deferredLSPWorkKey, error) {
	var key deferredLSPWorkKey
	take := func() (string, error) {
		var out strings.Builder
		for len(encoded) > 0 {
			c := encoded[0]
			encoded = encoded[1:]
			if c != 0 {
				out.WriteByte(c)
				continue
			}
			if len(encoded) == 0 {
				break
			}
			c = encoded[0]
			encoded = encoded[1:]
			if c == 0 {
				return out.String(), nil
			}
			if c != 255 {
				break
			}
			out.WriteByte(0)
		}
		return "", fmt.Errorf("invalid LSP spool key")
	}
	var err error
	if key.filePath, err = take(); err != nil {
		return key, err
	}
	if len(encoded) < 8 {
		return key, fmt.Errorf("invalid LSP spool line")
	}
	line := int64(binary.BigEndian.Uint64([]byte(encoded[:8])) ^ (uint64(1) << 63))
	key.line = int(line)
	if int64(key.line) != line {
		return key, fmt.Errorf("LSP spool line overflows int")
	}
	encoded = encoded[8:]
	if key.from, err = take(); err != nil {
		return key, err
	}
	kind, err := take()
	if err != nil {
		return key, err
	}
	key.kind = graph.EdgeKind(kind)
	if key.target, err = take(); err != nil {
		return key, err
	}
	if encoded != "" {
		return key, fmt.Errorf("trailing LSP spool key bytes")
	}
	return key, nil
}
