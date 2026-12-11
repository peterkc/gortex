package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"
)

// rebuildFileSummaryValidator compares the complete successful reply after
// fields, format, budget, and riders have been applied. The reply must not
// yet carry its own ETag. Add the tag only after this check, reserving its
// space in any applicable budget; do not reshape the reply afterwards.
func rebuildFileSummaryValidator(rendered *mcp.CallToolResult, ifNoneMatch string) (etag string, match bool, err error) {
	if rendered == nil || rendered.IsError {
		return "", false, nil
	}
	body, err := json.Marshal(rendered)
	if err != nil {
		return "", false, err
	}
	sum := sha256.Sum256(body)
	etag = "summary-v1-" + hex.EncodeToString(sum[:])
	return etag, ifNoneMatch == etag, nil
}
