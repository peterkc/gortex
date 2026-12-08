package pathkey

import (
	"path"
	"strings"
)

// FrozenNamespaceKeyLimit bounds the byte length of a frozen namespace key.
const FrozenNamespaceKeyLimit = 4096

// ValidFrozenNamespaceKey reports whether key is a representable non-root
// checkout path. It does not prove either presence or absence in the namespace.
func ValidFrozenNamespaceKey(key string) bool {
	return len(key) > 0 && len(key) <= FrozenNamespaceKeyLimit && key != "." && key != ".." &&
		!path.IsAbs(key) && !strings.HasPrefix(key, "../") && !strings.ContainsAny(key, "\\:\x00") && path.Clean(key) == key
}
