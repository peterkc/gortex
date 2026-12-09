package resolver

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const rebuildJSTSClosureRows = 16 << 10
const rebuildJSTSClosureBytes = 16 << 20

type rebuildJSTSCallKey struct {
	file, module, name, member string
	checkNativeValue           bool
}

func rebuildJSTSImportCallKey(e *graph.Edge, fact []string) (rebuildJSTSCallKey, bool) {
	if e.Kind != graph.EdgeCalls || len(fact) != 4 || fact[0] != "import" ||
		fact[1] == "" || fact[2] == "" || fact[2] == "*" && fact[3] == "" {
		return rebuildJSTSCallKey{}, false
	}
	return rebuildJSTSCallKey{e.FilePath, fact[1], fact[2], fact[3], fact[3] == "" && graph.UnresolvedName(e.To) == fact[2]}, true
}

func (k rebuildJSTSCallKey) relative() bool {
	return strings.HasPrefix(k.module, "./") || strings.HasPrefix(k.module, "../")
}

type rebuildJSTSExportState struct {
	file, name, member string
}

type rebuildJSTSHeldObservation struct {
	language, cause string
}

type rebuildJSTSCallAnswer struct {
	target, file string
	kind         graph.NodeKind
	rootSelected bool
	held         []rebuildJSTSHeldObservation
}

// The module facts are raw extraction evidence and are independent of whether
// any corresponding Imports or ReExports row has moved in the current page.
// Only a complete, unique selected declaration can stamp a call.
func rebuildJSTSCallQuery(ctx context.Context, f *rebuildLinkFrontier, edge *graph.Edge) (rebuildMainQuery, bool, error) {
	raw, exists := edge.Meta[graph.RebuildJSTSCallMeta]
	if edge.Kind != graph.EdgeCalls || !exists {
		return rebuildMainQuery{}, false, nil
	}
	fact, ok := raw.([]string)
	if !ok || len(fact) != 4 {
		return rebuildMainQuery{}, true, fmt.Errorf("%w: invalid JS/TS call capture in %q", errRebuildMainRule, edge.FilePath)
	}
	var key rebuildJSTSCallKey
	switch fact[0] {
	case "local", "ordinary", "typed_member":
		return rebuildMainQuery{}, false, nil
	case "unbound", "shadow", "unknown", "super":
		return rebuildMainQuery{}, true, nil
	case "oversize":
		return rebuildMainQuery{}, true, fmt.Errorf("%w: JS/TS module capture in %q", store_pebble.ErrRebuildLinkInputSize, edge.FilePath)
	case "import":
		var valid bool
		if key, valid = rebuildJSTSImportCallKey(edge, fact); !valid {
			return rebuildMainQuery{}, true, fmt.Errorf("%w: invalid JS/TS import binding in %q", errRebuildMainRule, edge.FilePath)
		}
	default:
		return rebuildMainQuery{}, true, fmt.Errorf("%w: unknown JS/TS call capture in %q", errRebuildMainRule, edge.FilePath)
	}
	relative := key.relative()
	var prepared *rebuildJSTSCallAnswer
	if key.member != "" {
		answer, err := f.rebuildJSTSCallAnswer(ctx, edge, key)
		if err != nil {
			return rebuildMainQuery{}, true, err
		}
		if !relative && !answer.rootSelected && len(answer.held) == 0 {
			clear := f.imports.jstsReceiverScopeClear
			if clear == nil {
				return rebuildMainQuery{}, false, nil // direct native-parity caller
			}
			return rebuildMainQuery{}, true, resolveRebuildJSTSBuiltinReceiver(ctx, f, edge, key, clear)
		}
		prepared = &answer
	}
	return rebuildMainQuery{charge: len(key.file) + len(key.module) + len(key.name) + len(key.member), finish: func() error {
		var answer rebuildJSTSCallAnswer
		if prepared != nil {
			answer = *prepared
		} else {
			var err error
			answer, err = f.rebuildJSTSCallAnswer(ctx, edge, key)
			if err != nil {
				return err
			}
		}
		if f.imports.markImportIsolation != nil {
			event := fmt.Sprintf("%q/%q/%q/%q/%d", edge.From, edge.Kind, edge.To, edge.FilePath, edge.Line)
			for _, held := range answer.held {
				if err := f.imports.markImportIsolation(edge.FilePath, event, answer.file, held.language, held.cause); err != nil {
					return err
				}
			}
		}
		if answer.target != "" {
			edge.Meta = maps.Clone(edge.Meta)
			edge.To = answer.target
			edge.Origin, edge.Confidence = graph.OriginASTResolved, 0.9
			edge.Meta["resolution"] = "import_closure"
		} else if relative && len(answer.held) == 0 && key.member != "" {
			spec := key.module + "::" + key.member
			if graph.UnresolvedName(edge.To) == "extern::"+spec {
				// Do not reconsider same-name candidates after the closure.
				// A publishable build must already own this terminal.
				terminal := "dep::" + spec
				if f.imports.requireRelativeCallEndpoint {
					n, err := f.view.Node(ctx, terminal)
					if err != nil || n == nil {
						return err
					}
				}
				edge.To = terminal
			}
		}
		return nil
	}}, true, nil
}

func resolveRebuildJSTSBuiltinReceiver(ctx context.Context, f *rebuildLinkFrontier, edge *graph.Edge, key rebuildJSTSCallKey, clear func(string) (bool, error)) error {
	if !isNodeCoreModule(key.module) || graph.UnresolvedName(edge.To) != "extern::"+key.module+"::"+key.member {
		return nil
	}
	proved, err := clear(key.file)
	if err != nil || !proved {
		return err
	}
	caller, err := f.view.Node(ctx, edge.From)
	if err != nil {
		return err
	}
	terminal := graph.StubID(stubRepoPrefixForCaller(edge.From, caller), graph.StubKindStdlib, key.module, key.member)
	n, err := f.view.Node(ctx, terminal)
	if err != nil || n == nil {
		return err
	}
	edge.To = terminal
	return nil
}

func rebuildJSTSLocalOnly(edge *graph.Edge) bool {
	fact, _ := edge.Meta[graph.RebuildJSTSCallMeta].([]string)
	return edge.Kind == graph.EdgeCalls && len(fact) == 4 && fact[0] == "local"
}

// One binding closure retains at most one target and records ambiguity. Work
// and retained bytes are charged even on duplicates, failed lookups and
// repeated exports. A completed page cache does not retain decoded nodes.
func (f *rebuildLinkFrontier) rebuildJSTSCallAnswer(ctx context.Context, edge *graph.Edge, key rebuildJSTSCallKey) (rebuildJSTSCallAnswer, error) {
	if err := ctx.Err(); err != nil {
		return rebuildJSTSCallAnswer{}, err
	}
	if answer, ok := f.jstsAnswers[key]; ok {
		return answer, nil
	}
	closure := rebuildJSTSClosure{frontier: f, edge: edge, seen: make(map[rebuildJSTSExportState]bool)}
	caller, err := closure.node(ctx, key.file)
	if err != nil {
		return rebuildJSTSCallAnswer{}, err
	}
	if caller == nil || caller.Kind != graph.KindFile || caller.FilePath != key.file || !isJSTSPath(key.file) {
		return rebuildJSTSCallAnswer{}, fmt.Errorf("%w: missing JS/TS call owner in %q", errRebuildMainRule, key.file)
	}
	facts, ok := caller.Meta[graph.RebuildJSTSModuleMeta].([]string)
	if !ok || len(facts) == 0 || facts[0] != "module" {
		return rebuildJSTSCallAnswer{}, fmt.Errorf("%w: missing JS/TS caller module capture in %q", errRebuildMainRule, key.file)
	}
	file, err := closure.modulePoint(ctx, key.file, key.module, key.name)
	if err != nil {
		return rebuildJSTSCallAnswer{}, err
	}
	closure.answer.rootSelected = file != "" || closure.incomplete
	name, member := key.name, key.member
	if name == "*" {
		name, member = member, ""
	}
	if file != "" {
		if err := closure.walk(ctx, rebuildJSTSExportState{file, name, member}); err != nil {
			return rebuildJSTSCallAnswer{}, err
		}
	}
	if closure.answer.target != "" && (closure.answer.kind == graph.KindVariable || closure.answer.kind == graph.KindConstant) && key.checkNativeValue && !closure.ambiguous && !closure.incomplete {
		if err := closure.checkValueAmbiguity(ctx, key.file, key.name); err != nil {
			return rebuildJSTSCallAnswer{}, err
		}
	}
	answer := closure.answer
	if closure.ambiguous || closure.incomplete {
		answer.target, answer.file = "", ""
	}
	charge := len(key.file) + len(key.module) + len(key.name) + len(key.member) + len(answer.file) + len(answer.target) + 128
	for _, held := range answer.held {
		charge += len(held.language) + len(held.cause) + 32
	}
	if len(f.jstsAnswers) < resolvePendingPageRows && charge <= rebuildJSTSClosureBytes-f.jstsAnswerBytes {
		if f.jstsAnswers == nil {
			f.jstsAnswers = make(map[rebuildJSTSCallKey]rebuildJSTSCallAnswer)
		}
		f.jstsAnswers[key] = answer
		f.jstsAnswerBytes += charge
	}
	return answer, nil
}

type rebuildJSTSClosure struct {
	frontier              *rebuildLinkFrontier
	edge                  *graph.Edge
	seen                  map[rebuildJSTSExportState]bool
	pending               []rebuildJSTSExportState
	answer                rebuildJSTSCallAnswer
	rows, bytes, heldHits int
	ambiguous, incomplete bool
	checkingCompetitors   bool
	aliasClosure          bool
}

func (c *rebuildJSTSClosure) charge(ctx context.Context, bytes int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.rows == rebuildJSTSClosureRows || bytes > rebuildJSTSClosureBytes-c.bytes ||
		c.frontier.jstsWorkRows == 64*rebuildJSTSClosureRows || bytes > 64*rebuildJSTSClosureBytes-c.frontier.jstsWorkBytes {
		return fmt.Errorf("%w: JS/TS import closure for %q in %q", store_pebble.ErrRebuildLinkInputSize, c.edge.To, c.edge.FilePath)
	}
	c.rows++
	c.bytes += bytes
	c.frontier.jstsWorkRows++
	c.frontier.jstsWorkBytes += bytes
	return nil
}

func (c *rebuildJSTSClosure) observe(language, cause string) {
	if language == "" {
		return
	}
	c.heldHits++
	item := rebuildJSTSHeldObservation{language, cause}
	if !slices.Contains(c.answer.held, item) {
		c.answer.held = append(c.answer.held, item)
	}
}

func (c *rebuildJSTSClosure) node(ctx context.Context, id string) (*graph.Node, error) {
	if err := c.charge(ctx, len(id)+64); err != nil {
		return nil, err
	}
	return c.frontier.view.Node(ctx, id)
}

func (c *rebuildJSTSClosure) modulePoint(ctx context.Context, file, module, name string) (string, error) {
	source, err := c.node(ctx, file)
	if err != nil || source == nil {
		return "", err
	}
	if source.Kind != graph.KindFile || source.FilePath != file || !isJSTSPath(file) {
		return "", nil
	}
	spec := module
	if name != "*" && name != "" {
		spec += "::" + name
	}
	in := c.frontier.imports.jsts
	in.observe = c.observe
	aliased := false
	if resolve := in.pathAlias; resolve != nil {
		in.pathAlias = func(caller, module string) (string, string, error) {
			stem, held, err := resolve(caller, module)
			aliased = aliased || stem != ""
			return stem, held, err
		}
	}
	imp := graph.Edge{From: file, FilePath: file, Kind: graph.EdgeImports, To: "unresolved::import::" + spec}
	target, _, err := resolveRebuildJSTSImport(&imp, source, spec, func(id string) (*graph.Node, error) {
		return c.node(ctx, id)
	}, in)
	if err != nil {
		return "", err
	}
	// Native's alias stem only identifies a site needing proof; it does not
	// identify the file. Leave Node builtins and colon-specifier limits alone.
	if prove := c.frontier.imports.jstsCallAlias; aliased && prove != nil &&
		!isNodeCoreModule(module) && !strings.ContainsRune(module, ':') {
		file, err := prove(file, module)
		if err != nil {
			return "", err
		}
		if file != "" {
			n, err := c.node(ctx, file)
			if err != nil {
				return "", err
			}
			if n != nil && n.Kind == graph.KindFile && n.ID == file && n.FilePath == file &&
				isJSTSPath(file) && n.RepoPrefix == source.RepoPrefix {
				c.aliasClosure = c.aliasClosure || !c.checkingCompetitors
				return file, nil
			}
		}
	}
	// An unproved alias hit owns the receiver miss. Do not fall back.
	if aliased || target != nil && !strings.HasPrefix(module, "./") && !strings.HasPrefix(module, "../") {
		c.incomplete = true
		return "", nil
	}
	if target == nil {
		c.incomplete = c.incomplete || c.aliasClosure
		return "", nil
	}
	path := target.FilePath
	if target.Kind == graph.KindFile && path == "" {
		path = target.ID
	}
	n, err := c.node(ctx, path)
	if err != nil || n == nil {
		return "", err
	}
	if n.Kind != graph.KindFile || n.ID != path || n.FilePath != path || !isJSTSPath(path) || n.RepoPrefix != source.RepoPrefix {
		return "", nil
	}
	if c.aliasClosure {
		proved, err := c.frontier.imports.jstsCallAlias(file, module)
		if err != nil {
			return "", err
		}
		if proved != path {
			c.incomplete = true
			return "", nil
		}
	}
	if !c.checkingCompetitors && !rebuildJSTSUncapturedHost(path) {
		// The native import row keeps its first hit. The call closure
		// also needs to know whether the relative stem has an alternative.
		stem := expandJSTSSpecifier(nil, file, module)
		stem = stem[:len(stem)-len(jsTSExt(stem))]
		var probeErr error
		alternate := probeJSTSFile(func(id string) *graph.Node {
			if id == path || probeErr != nil {
				return nil
			}
			var sibling *graph.Node
			sibling, probeErr = c.node(ctx, id)
			return sibling
		}, stem)
		if probeErr != nil {
			return "", probeErr
		}
		if alternate != "" {
			c.incomplete = true
		}
	}
	ext := jsTSExt(module)
	if !c.checkingCompetitors && ext != "" && jsTSExt(path) == ext {
		stem := strings.TrimSuffix(path, ext)
		for _, counterpart := range jsTSEmittedSourceExts[ext] {
			sibling, err := c.node(ctx, stem+counterpart)
			if err != nil {
				return "", err
			}
			if sibling != nil && sibling.Kind == graph.KindFile {
				c.incomplete = true // Native's verbatim hit can contradict TS.
				break
			}
			if held := in.heldPoint; held != nil {
				language, err := held(stem+counterpart, true)
				if err != nil {
					return "", err
				}
				c.observe(language, "held-endpoint")
			}
		}
	}
	return path, nil
}

// Host templates can carry JS/TS imports, but their recording path alone
// does not identify a JS/TS source occurrence.
func rebuildJSTSSource(file string) bool {
	return isJSTSPath(file) && !rebuildJSTSUncapturedHost(file)
}

func rebuildJSTSUncapturedHost(file string) bool {
	switch jsTSExt(file) {
	case ".vue", ".svelte", ".astro":
		return true
	}
	return false
}

func (c *rebuildJSTSClosure) walk(ctx context.Context, root rebuildJSTSExportState) error {
	c.pending = append(c.pending, root)
	for len(c.pending) != 0 {
		last := len(c.pending) - 1
		s := c.pending[last]
		c.pending = c.pending[:last]
		if err := c.charge(ctx, len(s.file)+len(s.name)+len(s.member)+64); err != nil {
			return err
		}
		if c.seen[s] {
			continue
		}
		c.seen[s] = true
		node, err := c.node(ctx, s.file)
		if err != nil {
			return err
		}
		if node == nil || rebuildJSTSUncapturedHost(s.file) {
			c.incomplete = true
			continue
		}
		facts, ok := node.Meta[graph.RebuildJSTSModuleMeta].([]string)
		if !ok || len(facts) == 0 || (len(facts)-1)%4 != 0 {
			return fmt.Errorf("%w: missing or invalid JS/TS module facts for %q", errRebuildMainRule, s.file)
		}
		switch facts[0] {
		case "module":
		case "script", "unknown":
			c.incomplete = true
			continue
		case "oversize":
			return fmt.Errorf("%w: JS/TS module capture in %q", store_pebble.ErrRebuildLinkInputSize, s.file)
		default:
			return fmt.Errorf("%w: invalid JS/TS module state in %q", errRebuildMainRule, s.file)
		}
		explicit := false
		for i := 1; i < len(facts); i += 4 {
			public, module, upstream := facts[i], facts[i+1], facts[i+2]
			if err := c.charge(ctx, len(public)+len(module)+len(upstream)+len(facts[i+3])+64); err != nil {
				return err
			}
			line, err := strconv.Atoi(facts[i+3])
			if err != nil || line < 0 || module != "" && line != 0 || public == "" || upstream == "" || public == "*" && (module == "" || upstream != "*") {
				return fmt.Errorf("%w: invalid JS/TS export in %q", errRebuildMainRule, s.file)
			}
			if public == s.name && public != "\x00import" {
				explicit = true
			}
		}
		for i := 1; i < len(facts); i += 4 {
			public, module, upstream := facts[i], facts[i+1], facts[i+2]
			if err := ctx.Err(); err != nil {
				return err
			}
			if public != s.name && (explicit || public != "*" || s.name == "default") {
				continue
			}
			if module == "" {
				if s.member != "" {
					c.incomplete = true // an ordinary exported object is not a namespace
					continue
				}
				line, _ := strconv.Atoi(facts[i+3])
				if err := c.terminal(ctx, s.file, upstream, node.RepoPrefix, line); err != nil {
					return err
				}
				continue
			}
			name, member := upstream, s.member
			if public == "*" {
				name = s.name
			} else if upstream == "*" {
				// An explicitly exported namespace answers only member calls.
				if member == "" {
					c.incomplete = true
					continue
				}
				name, member = member, ""
			}
			before := c.heldHits
			file, err := c.modulePoint(ctx, s.file, module, upstream)
			if err != nil {
				return err
			}
			if file == "" {
				// Held alternatives do not make an isolated live winner ambiguous.
				// Even repeated observations must remain attribution-only.
				if c.heldHits == before {
					c.incomplete = true
				}
				continue
			}
			if err := c.charge(ctx, len(file)+len(name)+len(member)+64); err != nil {
				return err
			}
			c.pending = append(c.pending, rebuildJSTSExportState{file, name, member})
		}
	}
	return nil
}

func (c *rebuildJSTSClosure) terminal(ctx context.Context, file, name, repo string, line int) error {
	if line <= 0 {
		c.incomplete = true
		return nil
	}
	n, err := c.node(ctx, file+"::"+name)
	if err != nil {
		return err
	}
	if n == nil {
		if held := c.frontier.imports.jsts.heldPoint; held != nil {
			language, err := held(file+"::"+name, false)
			if err != nil {
				return err
			}
			c.observe(language, "held-endpoint")
			if language != "" {
				return nil
			}
		}
		c.incomplete = true
		return nil
	}
	if n.StartLine != line || n.FilePath != file || n.RepoPrefix != repo || !isImportableCallee(n, name) || !rebuildFunctionCandidateEligible(c.edge, n) {
		c.incomplete = true
		return nil
	}
	if err := c.charge(ctx, len(file)+len(n.ID)+64); err != nil {
		return err
	}
	defines, err := c.frontier.view.Edge(ctx, graph.EdgeIdentity{From: file, To: n.ID, Kind: graph.EdgeDefines, FilePath: file, Line: line})
	if err != nil {
		return err
	}
	if defines == nil {
		c.incomplete = true
		return nil
	}
	_, langs := resolverCompatibleLanguages("typescript")
	if !slices.Contains(langs, strings.ToLower(n.Language)) {
		c.incomplete = true
		return nil
	}
	if c.answer.target != "" && c.answer.target != n.ID {
		c.ambiguous = true
		return nil
	}
	c.answer.target, c.answer.file, c.answer.kind = n.ID, n.FilePath, n.Kind
	return nil
}

// Native's multi-import value case deliberately refuses rather than turning
// a file-level collision into a new edge. Keep that conservative boundary
// for an otherwise exact same-spelling bare value call. This traversal never
// supplies a winner, follows direct imports only at the caller, and shares
// the binding closure's bounds and held observations.
func (c *rebuildJSTSClosure) checkValueAmbiguity(ctx context.Context, caller, name string) error {
	c.checkingCompetitors = true
	pending := []string{caller}
	seen := make(map[string]bool)
	for len(pending) != 0 {
		file := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if err := c.charge(ctx, len(file)+64); err != nil {
			return err
		}
		if seen[file] {
			continue
		}
		seen[file] = true
		n, err := c.node(ctx, file)
		if err != nil {
			return err
		}
		if n == nil {
			continue
		}
		if file != caller && file != c.answer.file {
			candidate, err := c.node(ctx, file+"::"+name)
			if err != nil {
				return err
			}
			if candidate != nil && candidate.FilePath == file && isImportableCallee(candidate, name) && !graph.IsReExportNode(candidate) {
				c.ambiguous = true
			}
		}
		if rebuildJSTSUncapturedHost(file) {
			continue // exact competing point above; no host capture to traverse
		}
		facts, ok := n.Meta[graph.RebuildJSTSModuleMeta].([]string)
		if !ok || len(facts) == 0 || (len(facts)-1)%4 != 0 {
			return fmt.Errorf("%w: missing value ambiguity capture in %q", errRebuildMainRule, file)
		}
		if facts[0] == "oversize" {
			return fmt.Errorf("%w: JS/TS module capture in %q", store_pebble.ErrRebuildLinkInputSize, file)
		}
		for i := 1; i < len(facts); i += 4 {
			public, module, upstream := facts[i], facts[i+1], facts[i+2]
			if module == "" || (public == "\x00import") != (file == caller) {
				if err := ctx.Err(); err != nil {
					return err
				}
				continue
			}
			if err := c.charge(ctx, len(public)+len(module)+len(upstream)+len(facts[i+3])+64); err != nil {
				return err
			}
			target, err := c.modulePoint(ctx, file, module, upstream)
			if err != nil {
				return err
			}
			if target != "" && !seen[target] {
				if err := c.charge(ctx, len(target)+32); err != nil {
					return err
				}
				pending = append(pending, target)
			}
		}
	}
	return nil
}
