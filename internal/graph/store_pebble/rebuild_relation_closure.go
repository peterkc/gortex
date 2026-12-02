package store_pebble

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
)

// RebuildRelationClosure is one projection of native relation dependencies.
// Keys only nominate coverage. They never enter the linking view.
type RebuildRelationClosure byte

const (
	RebuildRelationName RebuildRelationClosure = iota + 1
	RebuildRelationPath
	RebuildRelationPass
	RebuildRelationGuardReexport
)

// RebuildRelationGuardScope is the global import/re-export activation cohort.
const RebuildRelationGuardScope = "guard-import-closure"

type RebuildRelationClosureEmit func(RebuildRelationClosure, string) error

type RebuildRelationClosureSeed func(RebuildRelationClosure, string, string) error

// RebuildRelationClosureBridge nominates output candidates when an initial
// held seed meets a selected site's input cohort. It cannot elect a target.
type RebuildRelationClosureBridge func(input RebuildRelationClosure, inputToken string, output RebuildRelationClosure, outputToken string) error

// RebuildRelationClosureExpand records the ordinary candidate key of a live
// site. Only a propagated pass-file token can activate it.
type RebuildRelationClosureExpand func(fileToken string, output RebuildRelationClosure, outputToken string) error

type RebuildRelationClosureRules struct {
	Node func(n *graph.Node, held bool, emit RebuildRelationClosureEmit) error
	Edge func(e *graph.Edge, source, target *graph.Node, held bool, emit RebuildRelationClosureEmit, seed RebuildRelationClosureSeed) error
	// Optional: called once for a selected node outside the private holdout.
	NodeBridge func(n *graph.Node, bridge RebuildRelationClosureBridge) error
	// Optional: marks exact guard candidate cohorts from a selected raw site.
	GuardEligible func(e *graph.Edge, source *graph.Node, mark func(string) error) error
	// Optional: called once for a raw edge with selected first-recorder custody.
	Bridge func(e *graph.Edge, source, target *graph.Node, bridge RebuildRelationClosureBridge) error
	// Optional: records (pass-file token -> ordinary output key) pairs at selected
	// first-recorder sites. The token should name the site's caller file.
	SiteExpand func(e *graph.Edge, source, target *graph.Node, expand RebuildRelationClosureExpand) error
	// Optional: records Path keys at selected first-recorder ReExports only.
	GuardReexportPath func(e *graph.Edge, mark func(string) error) error
}

type RebuildRelationClosureStats struct {
	Name, Path, Pass, GuardReexport                  uint64
	NameTime, PathTime, PassTime, GuardReexportTime  time.Duration
	ProjectionTime                                   time.Duration
	GuardHeldImportsExempted, GuardHeldImportsSeeded uint64
}

// MarkRebuildRelationClosures observes the raw FileGraph before the private
// cut. In particular it sees the first edge payload and the held file IDs
// (including checked skips), not a reopened receipt or a chosen live winner.
func (b *BuildStore) MarkRebuildRelationClosures(ctx context.Context, deferred []string, rules RebuildRelationClosureRules) (RebuildRelationClosureStats, error) {
	var stats RebuildRelationClosureStats
	trace := r52ClosureAttributionFromEnv()
	err := b.withWrites(func() error {
		if len(deferred) == 0 {
			return nil
		}
		return b.markRebuildRelationClosures(ctx, deferred, rules, &stats, trace)
	})
	trace.writeResult(stats, err)
	return stats, err
}

// Each scratch key contains a fixed-width cohort digest. Within the cohort,
// deferred languages precede candidates. Pebble orders and deduplicates
// both sides. One sequential read joins them without probing each name.
const (
	rebuildClosureColumn          byte = 'z'
	rebuildClosureResult          byte = 'Z'
	rebuildClosureExpansionColumn byte = 'x'
	rebuildClosureReexportColumn  byte = 'X'
	rebuildClosureImportColumn    byte = 'I'
)

type rebuildClosureFile struct{ file, language string }

func (b *BuildStore) markRebuildRelationClosures(ctx context.Context, deferred []string, rules RebuildRelationClosureRules, stats *RebuildRelationClosureStats, trace *r52ClosureAttribution) (err error) {
	for _, col := range []byte{rebuildClosureColumn, rebuildClosureResult, rebuildClosureBridgeColumn, rebuildClosurePropagatedColumn, rebuildClosureExpansionColumn, rebuildClosureReexportColumn, rebuildClosureImportColumn} {
		occupied, err := rebuildGuardHasPrefix(ctx, b.pending, rebuildHoldoutKey(col, nil))
		if err != nil {
			return err
		}
		if occupied {
			return invalid("relation closure scratch occupied")
		}
	}
	if b.rebuildLinksIsolated {
		return invalid("relation closure after the private cut")
	}
	defer func() {
		for _, col := range []byte{rebuildClosureColumn, rebuildClosureBridgeColumn, rebuildClosurePropagatedColumn, rebuildClosureExpansionColumn, rebuildClosureReexportColumn, rebuildClosureImportColumn} {
			p := rebuildHoldoutKey(col, nil)
			err = errors.Join(err, b.pending.DeleteRange(p, prefixEnd(p), pebble.NoSync))
		}
	}()
	seed := func(kind RebuildRelationClosure, token, language string) error {
		if token == "" || language == "" {
			return nil
		}
		return b.pending.Set(appendKeyString(append(rebuildClosureGroup(kind, token), 0), language), nil, pebble.NoSync)
	}
	project := func(deferred string, node *graph.Node, edge *graph.Edge, files ...string) RebuildRelationClosureEmit {
		var selected []rebuildClosureFile
		var loaded bool
		return func(kind RebuildRelationClosure, token string) error {
			if token == "" {
				return nil
			}
			if !loaded && deferred == "" {
				loaded = true
				for _, file := range files {
					language, err := b.rebuildIsolationFileLanguage(file)
					if err != nil {
						return err
					}
					if RebuildLinkedExtractor(language) {
						selected = append(selected, rebuildClosureFile{file, language})
					}
				}
			}
			if deferred != "" {
				return seed(kind, token, deferred)
			}
			key := append(rebuildClosureGroup(kind, token), 1)
			// Side 1 values are not used by the closure. Carry the exact token
			// through this disposable scratch row without changing its key.
			var attribution []byte
			if trace != nil && len(selected) != 0 && len(token) <= r52ClosureFieldLimit {
				attribution = []byte(token)
			}
			for _, f := range selected {
				if trace != nil && kind == RebuildRelationName && token == "framework:held-declaration\x00name" &&
					f.file == "internal/config/gitignore_chain.go" && f.language == "go" {
					trace.noteV4Origin(node, edge)
				}
				if err := b.pending.Set(keyStrings(key, f.file, f.language), attribution, pebble.NoSync); err != nil {
					return err
				}
			}
			return nil
		}
	}
	projectStart := time.Now()
	seen := make(map[string]bool, len(deferred))
	if err := b.visitRebuildHeldNodes(ctx, func(n *graph.Node, _ string, _ []byte) error {
		language, err := rebuildHeldLanguage(b.pending, n.ID)
		if err != nil {
			return err
		}
		seen[language] = true
		return rules.Node(n, true, project(language, nil, nil))
	}); err != nil {
		return err
	}
	if err := pendingVisit(ctx, b.pending, []byte{familyNode}, func(r row) error {
		n, err := decodeNode(r.value)
		if err != nil {
			return err
		}
		file := n.FilePath
		if file == "" && n.Kind == graph.KindFile {
			file = n.ID
		}
		if err := rules.Node(n, false, project("", n, nil, file)); err != nil {
			return err
		}
		if rules.NodeBridge == nil {
			return nil
		}
		// The raw node family also contains held winners until the cut.
		held, err := pendingGet(b.pending, rebuildHoldoutKey('l', pendingNodeKey(n.ID)), copyValue)
		if err != nil || held != nil {
			return err
		}
		return rules.NodeBridge(n, b.recordRebuildRelationBridge)
	}); err != nil {
		return err
	}
	if err := pendingVisit(ctx, b.pending, []byte{familyEdge, edgeOut}, func(r row) error {
		e, err := decodeEdge(r.value)
		if err != nil {
			return err
		}
		if e.Kind == graph.EdgeDefines || e.Kind == graph.EdgeContains {
			return nil // raw containment has no relation vote of its own
		}
		receipt, err := pendingGet(b.pending, rebuildHoldoutKey('e', r.key), copyValue)
		if err != nil {
			return err
		}
		source, err := b.pendingNode(e.From)
		if err != nil {
			return err
		}
		target, err := b.pendingNode(e.To)
		if err != nil {
			return err
		}
		files := []string{e.FilePath}
		if receipt == nil {
			owner, err := pendingGet(b.pending, rebuildHoldoutKey('p', r.key), copyValue)
			if err != nil {
				return err
			}
			if owner != nil {
				d := recordCursor{buf: owner}
				file, _ := d.str(), d.str()
				if err := d.finish(); err != nil {
					return err
				}
				files = append(files, file)
				if rules.GuardEligible != nil {
					if err := rules.GuardEligible(e, source, b.recordRebuildGuardEligibility); err != nil {
						return err
					}
				}
				if rules.Bridge != nil {
					if err := rules.Bridge(e, source, target, b.recordRebuildRelationBridge); err != nil {
						return err
					}
				}
				if rules.GuardReexportPath != nil && e.Kind == graph.EdgeReExports {
					if err := rules.GuardReexportPath(e, b.recordRebuildGuardReexportPath); err != nil {
						return err
					}
				}
				if rules.SiteExpand != nil {
					if err := rules.SiteExpand(e, source, target, b.recordRebuildRelationExpansion); err != nil {
						return err
					}
				}
			}
		}
		if source != nil {
			files = append(files, source.FilePath)
		}
		if target != nil {
			files = append(files, target.FilePath)
		}
		if err := rules.Edge(e, source, target, false, project("", nil, e, files...), seed); err != nil {
			return err
		}
		var sourceHeld, targetHeld string
		for i, id := range []string{e.From, e.To} {
			language, err := pendingGet(b.pending, rebuildHoldoutKey('l', pendingNodeKey(id)), func(raw []byte) (string, error) {
				return string(raw), nil
			})
			if err != nil {
				return err
			}
			if i == 0 {
				sourceHeld = language
			} else {
				targetHeld = language
			}
		}
		if receipt == nil && sourceHeld == "" {
			if err := b.recordRebuildGuardImportCaller(e, source); err != nil {
				return err
			}
		}
		var receiptLanguage string
		if receipt != nil {
			receiptLanguage, err = b.rebuildIsolationFileLanguage(string(receipt))
			if err != nil {
				return err
			}
			seen[receiptLanguage] = true
		}
		// Only a checked held file's own import can be exempt. Other
		// recorders and unknown callers keep the original activation.
		ownHeldImport := source != nil && source.Kind == graph.KindFile && source.ID == source.FilePath &&
			source.FilePath == e.FilePath && source.FilePath == string(receipt) && sourceHeld == receiptLanguage
		var seededImport bool
		projectHeld := func(language string) RebuildRelationClosureEmit {
			emit := project(language, nil, nil)
			if e.Kind != graph.EdgeImports {
				return emit
			}
			return func(kind RebuildRelationClosure, token string) error {
				if kind == RebuildRelationGuardReexport && token == RebuildRelationGuardScope {
					if ownHeldImport {
						key := keyStrings(rebuildHoldoutKey(rebuildClosureImportColumn, nil), source.FilePath, string(r.key), language)
						return b.pending.Set(key, nil, pebble.NoSync)
					}
					seededImport = true
				}
				return emit(kind, token)
			}
		}
		if receipt != nil {
			if err := rules.Edge(e, source, target, true, projectHeld(receiptLanguage), seed); err != nil {
				return err
			}
		}
		// A live recorder can point at a held declaration. That edge can
		// feed a later vote even though the recorder itself was selected.
		for _, language := range []string{sourceHeld, targetHeld} {
			if language != "" {
				if err := rules.Edge(e, source, target, true, projectHeld(language), seed); err != nil {
					return err
				}
			}
		}
		if seededImport {
			stats.GuardHeldImportsSeeded++
		}
		return nil
	}); err != nil {
		return err
	}
	if err := b.seedRebuildGuardImports(ctx, stats); err != nil {
		return err
	}
	// A fully shadowed receipt still belongs to the deferred census. Its
	// unproved input cannot establish a negative about path or later votes.
	for _, language := range deferred {
		if seen[language] {
			continue
		}
		if err := seed(RebuildRelationPass, "link-chain", language); err != nil {
			return err
		}
		if err := seed(RebuildRelationPath, "unproved-import-path", language); err != nil {
			return err
		}
		if rules.GuardEligible != nil {
			if err := seed(RebuildRelationGuardReexport, RebuildRelationGuardScope, language); err != nil {
				return err
			}
		}
	}
	if rules.GuardReexportPath != nil {
		if err := b.seedRebuildGuardReexportPaths(ctx); err != nil {
			return err
		}
	}
	if rules.NodeBridge != nil || rules.Bridge != nil {
		if err := b.propagateRebuildRelationBridges(ctx); err != nil {
			return err
		}
	}
	if rules.SiteExpand != nil {
		if err := b.expandRebuildRelationSites(ctx); err != nil {
			return err
		}
	}
	stats.ProjectionTime = time.Since(projectStart)
	for _, pass := range []struct {
		kind  RebuildRelationClosure
		count *uint64
		time  *time.Duration
	}{
		{RebuildRelationName, &stats.Name, &stats.NameTime},
		{RebuildRelationPath, &stats.Path, &stats.PathTime},
		{RebuildRelationPass, &stats.Pass, &stats.PassTime},
		{RebuildRelationGuardReexport, &stats.GuardReexport, &stats.GuardReexportTime},
	} {
		start := time.Now()
		count, err := b.applyRebuildRelationClosure(ctx, pass.kind, trace)
		if err != nil {
			return err
		}
		*pass.count, *pass.time = count, time.Since(start)
	}
	return nil
}

func rebuildClosureGroup(kind RebuildRelationClosure, token string) []byte {
	key := rebuildHoldoutKey(rebuildClosureColumn, []byte{byte(kind)})
	digest := blake3.Sum256([]byte(token))
	return append(key, digest[:]...)
}

// A live guard job may use the same caller path as a held file's import,
// even if its source ID came from a different receipt. Reads can promote to
// References in main. Do not require a source node to classify the fallback.
func (b *BuildStore) recordRebuildGuardImportCaller(e *graph.Edge, source *graph.Node) error {
	if e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeReferences && e.Kind != graph.EdgeReads {
		return nil
	}
	file := e.FilePath
	if source != nil && source.FilePath != "" {
		file = source.FilePath
	}
	if file == "" {
		return nil
	}
	language, err := b.rebuildIsolationFileLanguage(file)
	if err != nil || language == "" || RebuildLinkedExtractor(language) {
		return err
	}
	return b.pending.Set(keyStrings(rebuildHoldoutKey(rebuildClosureImportColumn, nil), file), nil, pebble.NoSync)
}

// The file's caller marker sorts before its held import rows. A proved
// held-only caller cannot change a published guard job. Otherwise replay the
// original GuardScope seed. Count distinct raw import edges, not languages.
func (b *BuildStore) seedRebuildGuardImports(ctx context.Context, stats *RebuildRelationClosureStats) error {
	prefix := rebuildHoldoutKey(rebuildClosureImportColumn, nil)
	var file, lastEdge string
	var live bool
	return pendingVisit(ctx, b.pending, prefix, func(r row) error {
		caller, rest, err := readKeyString(r.key[len(prefix):])
		if err != nil || caller == "" || len(r.value) != 0 {
			return invalid("invalid relation guard import caller")
		}
		if caller != file {
			file, lastEdge, live = caller, "", false
		}
		if len(rest) == 0 {
			live = true
			return nil
		}
		edge, rest, err := readKeyString(rest)
		if err != nil || edge == "" {
			return invalid("invalid relation guard import edge")
		}
		language, rest, err := readKeyString(rest)
		if err != nil || language == "" || len(rest) != 0 {
			return invalid("invalid relation guard import seed")
		}
		if edge != lastEdge {
			lastEdge = edge
			if live {
				stats.GuardHeldImportsSeeded++
			} else {
				stats.GuardHeldImportsExempted++
			}
		}
		if !live {
			return nil
		}
		key := append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0)
		return b.pending.Set(appendKeyString(key, language), nil, pebble.NoSync)
	})
}

// A selected re-export can change the guard's reachable directories for
// arbitrarily distant importers. Its original Path hits are guard inputs.
func (b *BuildStore) recordRebuildGuardReexportPath(token string) error {
	group := rebuildClosureGroup(RebuildRelationPath, token)[3:]
	return b.pending.Set(rebuildHoldoutKey(rebuildClosureReexportColumn, group), nil, pebble.NoSync)
}

// Run before the bridge scan: only original Path seeds can activate the
// global guard input. The output is a different kind, not a Path input.
func (b *BuildStore) seedRebuildGuardReexportPaths(ctx context.Context) error {
	markers := rebuildHoldoutKey(rebuildClosureReexportColumn, nil)
	return pendingVisit(ctx, b.pending, markers, func(r row) error {
		group := r.key[len(markers):]
		if len(group) != rebuildClosureGroupBytes || RebuildRelationClosure(group[0]) != RebuildRelationPath || len(r.value) != 0 {
			return invalid("invalid relation guard re-export path row")
		}
		prefix := append(rebuildHoldoutKey(rebuildClosureColumn, group), 0)
		return pendingVisit(ctx, b.pending, prefix, func(r row) error {
			language, rest, err := readKeyString(r.key[len(prefix):])
			if err != nil || language == "" || len(rest) != 0 || len(r.value) != 0 {
				return invalid("invalid relation guard re-export path seed")
			}
			key := append(rebuildClosureGroup(RebuildRelationGuardReexport, RebuildRelationGuardScope), 0)
			return b.pending.Set(appendKeyString(key, language), nil, pebble.NoSync)
		})
	})
}

const rebuildClosureFileTokenPrefix = "pass-file:"

// RebuildRelationFileToken identifies a pass at a caller file.
func RebuildRelationFileToken(pass, file string) string {
	if file == "" {
		return ""
	}
	return rebuildClosureFileTokenPrefix + pass + "\x00" + file
}

func (b *BuildStore) recordRebuildRelationExpansion(fileToken string, output RebuildRelationClosure, outputToken string) error {
	if fileToken == "" || outputToken == "" {
		return nil
	}
	body, ok := strings.CutPrefix(fileToken, rebuildClosureFileTokenPrefix)
	pass, file, _ := strings.Cut(body, "\x00")
	if !ok || pass == "" || file == "" {
		return invalid("invalid relation closure file token")
	}
	if output < RebuildRelationName || output > RebuildRelationPass || strings.HasPrefix(outputToken, rebuildClosureFileTokenPrefix) {
		return invalid("invalid relation closure expansion output")
	}
	from := rebuildClosureGroup(RebuildRelationPass, fileToken)[3:]
	to := rebuildClosureGroup(output, outputToken)[3:]
	return b.pending.Set(append(rebuildHoldoutKey(rebuildClosureExpansionColumn, from), to...), nil, pebble.NoSync)
}

// Read only the completed bridge outputs, never the ordinary join. Expanded
// keys cannot become bridge inputs or activate another file expansion.
func (b *BuildStore) expandRebuildRelationSites(ctx context.Context) error {
	pairs := rebuildHoldoutKey(rebuildClosureExpansionColumn, nil)
	var last [rebuildClosureGroupBytes]byte
	var languages []string
	return pendingVisit(ctx, b.pending, pairs, func(r row) error {
		body := r.key[len(pairs):]
		if len(body) != 2*rebuildClosureGroupBytes || len(r.value) != 0 {
			return invalid("invalid relation closure expansion row")
		}
		from, to := body[:rebuildClosureGroupBytes], body[rebuildClosureGroupBytes:]
		output := RebuildRelationClosure(to[0])
		if RebuildRelationClosure(from[0]) != RebuildRelationPass || output < RebuildRelationName || output > RebuildRelationPass {
			return invalid("invalid relation closure expansion kind")
		}
		group := [rebuildClosureGroupBytes]byte(from)
		if group != last {
			last, languages = group, languages[:0]
			prefix := rebuildHoldoutKey(rebuildClosurePropagatedColumn, from)
			if err := pendingVisit(ctx, b.pending, prefix, func(r row) error {
				language, rest, err := readKeyString(r.key[len(prefix):])
				if err != nil || language == "" || len(rest) != 0 || len(r.value) != 0 {
					return invalid("invalid relation closure expansion seed")
				}
				languages = append(languages, language)
				return nil
			}); err != nil {
				return err
			}
		}
		for _, language := range languages {
			key := append(rebuildHoldoutKey(rebuildClosureColumn, to), 0)
			if err := b.pending.Set(appendKeyString(key, language), nil, pebble.NoSync); err != nil {
				return err
			}
		}
		return nil
	})
}

// Guard sites independently establish which candidate groups are eligible.
// A marker has no extractor or destination row and never enters propagation.
func (b *BuildStore) recordRebuildGuardEligibility(token string) error {
	if token == "" || token == RebuildRelationGuardScope {
		return invalid("invalid relation guard eligibility token")
	}
	key := append(rebuildClosureGroup(RebuildRelationGuardReexport, token), 0)
	return b.pending.Set(key, nil, pebble.NoSync)
}

func (b *BuildStore) applyRebuildRelationClosure(ctx context.Context, kind RebuildRelationClosure, trace *r52ClosureAttribution) (uint64, error) {
	prefix := rebuildHoldoutKey(rebuildClosureColumn, []byte{byte(kind)})
	var cohort, guardGroup [32]byte
	var deferred, activation []string
	guard := kind == RebuildRelationGuardReexport
	if guard {
		group := rebuildClosureGroup(kind, RebuildRelationGuardScope)
		guardGroup = [32]byte(group[len(prefix):])
		seedPrefix := append(group, 0)
		if err := pendingVisit(ctx, b.pending, seedPrefix, func(r row) error {
			language, rest, err := readKeyString(r.key[len(seedPrefix):])
			if err != nil || language == "" || len(rest) != 0 || len(r.value) != 0 {
				return invalid("invalid relation guard activation seed")
			}
			activation = append(activation, language)
			return nil
		}); err != nil {
			return 0, err
		}
	}
	var count uint64
	err := pendingVisit(ctx, b.pending, prefix, func(r row) error {
		body := r.key[len(prefix):]
		if len(body) < len(cohort)+1 {
			return invalid("short relation closure row")
		}
		group := [32]byte(body[:len(cohort)])
		if cohort != group {
			cohort, deferred = group, deferred[:0]
		}
		if guard && body[len(cohort)] == 0 {
			if group != guardGroup && (len(body) != len(cohort)+1 || len(r.value) != 0) {
				return invalid("invalid relation guard eligibility marker")
			}
			// Global seeds were checked above; all other side-0 rows are
			// selected-site markers, not language seeds. This joins two
			// independent inputs, not another bridge propagation.
			deferred = activation
			return nil
		}
		first, rest, err := readKeyString(body[len(cohort)+1:])
		if err != nil {
			return err
		}
		switch body[len(cohort)] {
		case 0:
			if len(rest) != 0 {
				return invalid("invalid relation closure seed key")
			}
			deferred = append(deferred, first)
			return nil
		case 1:
		default:
			return invalid("invalid relation closure side")
		}
		supported, rest, err := readKeyString(rest)
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return invalid("invalid relation closure candidate key")
		}
		for _, language := range deferred {
			key := keyStrings(rebuildHoldoutKey(rebuildClosureResult, nil), first, supported, language)
			if err := b.pending.Set(key, nil, pebble.NoSync); err != nil {
				return err
			}
			count++ // a joined hit, including pairs already hit by another cohort
			if trace != nil {
				trace.hit(kind, r.value, r52ClosureTriple{first, supported, language})
			}
		}
		return nil
	})
	return count, err
}

// FinishRebuildRelationClosures runs after the retained observers and before
// restore clears the holdout rows. Only a cause for the same file/extractor
// pair subsumes a coarse hit; a different language's mark is not evidence.
// This keeps the same partial file pairs and coverage dependencies, not the
// same per-cause rows: a subsumed pair gets no additional held-scope event.
func (b *BuildStore) FinishRebuildRelationClosures(ctx context.Context) error {
	return b.withWrites(func() error {
		prefix := rebuildHoldoutKey(rebuildClosureResult, nil)
		return pendingVisit(ctx, b.pending, prefix, func(r row) error {
			names := [3]string{}
			body := r.key[len(prefix):]
			for i := range names {
				var err error
				names[i], body, err = readKeyString(body)
				if err != nil {
					return err
				}
			}
			if len(body) != 0 {
				return invalid("invalid relation closure pair key")
			}
			marked, err := rebuildGuardHasPrefix(ctx, b.pending, keyStrings([]byte{'i'}, names[:]...))
			if err != nil || marked {
				return err
			}
			return b.markRebuildIsolationAffected(ctx, RebuildIsolationAffectedScope{
				FilePath: names[0], SupportedLanguage: names[1], DeferredLanguage: names[2], Cause: "held-scope",
			}, "held-scope")
		})
	})
}
