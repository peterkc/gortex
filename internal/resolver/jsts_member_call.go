package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

const jsMemberCall = "js_member_call"

// IsJSTSMemberCall reports whether a call carries selector evidence, not
// evidence of which declaration it calls. A selector cannot name a free
// function through the generic name fallback. Module-qualified extern stubs
// already go through a different resolution path.
func IsJSTSMemberCall(e *graph.Edge) bool {
	if e.Kind != graph.EdgeCalls {
		return false
	}
	if !strings.HasPrefix(graph.UnresolvedName(e.To), "*.") && e.Meta[jsMemberCall] != true && edgeReceiverType(e) == "" {
		return false
	}
	file := jsTSImportCallerFile(e)
	if isJSTSPath(file) {
		return true
	}
	// Inline JS calls carry the HTML host path, not the script language.
	switch jsTSExt(file) {
	case ".xsjs", ".xsjslib", ".html", ".htm":
		return true
	}
	return false
}

// JSTSMemberRestubTarget rebuilds the extracted selector stub from a bound
// call, discarding the marker now that the target carries the shape again.
func JSTSMemberRestubTarget(e *graph.Edge, name string) string {
	if !IsJSTSMemberCall(e) {
		return ""
	}
	delete(e.Meta, jsMemberCall)
	return graph.UnresolvedMarker + "*." + name
}

// keepJSTSMemberCall preserves the selector shape after a *. stub binds, so
// an edit to the callee can restore the same stub instead of a bare name.
func keepJSTSMemberCall(e *graph.Edge) {
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	e.Meta[jsMemberCall] = true
}
