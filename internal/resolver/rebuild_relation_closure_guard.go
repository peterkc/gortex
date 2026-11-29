package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func rebuildGuardReceiverKey(repo, receiver string) string {
	return "guard-type\x00" + repo + "\x00" + receiver
}

func rebuildGuardCandidateKey(repo, language, role, name string) string {
	return "guard-candidate\x00" + repo + "\x00" + language + "\x00" + role + "\x00" + name
}

func rebuildRelationGuardNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool) error {
	if n.Name == "" || len(withoutAttributedTerminals([]*graph.Node{n})) == 0 {
		return nil
	}
	if held {
		if n.Kind == graph.KindType || n.Kind == graph.KindInterface {
			// hasInRepoType deliberately has no language filter.
			return emit(store_pebble.RebuildRelationName, rebuildGuardReceiverKey(n.RepoPrefix, n.Name))
		}
		return nil
	}
	var roles []string
	if n.Kind == graph.KindMethod || n.Kind == graph.KindFunction {
		roles = append(roles, "callable")
		if loneMemberLang(n.Language) && (n.Kind == graph.KindMethod || n.Language == "java") {
			roles = append(roles, "member")
			if n.Language == "java" {
				roles = append(roles, "java-bare")
			}
		}
	} else if isTypeNodeKind(n.Kind) {
		roles = append(roles, "type")
	} else if (n.Kind == graph.KindVariable || n.Kind == graph.KindConstant) && n.ID == n.FilePath+"::"+n.Name && !graph.IsReExportNode(n) {
		// The ordinary web call resolver can nominate a unique value callee.
		roles = append(roles, "web-value")
	}
	for _, role := range roles {
		kind := store_pebble.RebuildRelationName
		if role == "callable" || role == "web-value" || role == "type" {
			kind = store_pebble.RebuildRelationGuardReexport
		}
		for _, language := range []string{n.Language, "*"} {
			if err := emit(kind, rebuildGuardCandidateKey(n.RepoPrefix, language, role, n.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// The raw edge's first recorder is selected by the engine. The guard's native
// callerRepoPrefix uses the source's RepoPrefix, or the empty repository when
// the source is missing; a directory name is not a repository identity.
func rebuildGuardSite(e *graph.Edge, source *graph.Node) (repo, name, receiver, role string, languages []string) {
	kind := e.Kind
	if kind == graph.EdgeReads {
		// Main can promote a weak bare-name/member read when it binds a
		// callable. Project the possible guard job, not all raw reads.
		switch rebuildMainBatchFamily(e, graph.UnresolvedName(e.To)) {
		case "member", "function":
			kind = graph.EdgeReferences
		}
	}
	if !guardCandidateJob(&reindexJob{kind: kind, oldTo: e.To, origin: e.Origin, confidence: e.Confidence}) {
		return
	}
	name, member := strings.CutPrefix(graph.UnresolvedName(e.To), "*.")
	if source != nil {
		repo = source.RepoPrefix
	}
	_, languages = resolverCompatibleLanguages(rebuildRelationSourceLanguage(source))
	if len(languages) == 0 {
		languages = []string{"*"}
	}
	if receiver = edgeReceiverType(e); receiver == "" {
		return
	}
	for _, language := range languages {
		if member && (language == "*" || loneMemberLang(language)) {
			role = "member"
			break
		}
		if !member && (language == "*" || language == "java") {
			role = "java-bare"
			break
		}
	}
	return
}

func rebuildRelationGuardEdge(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, _ *graph.Node, held bool) error {
	if held {
		if e.Kind != graph.EdgeImports && e.Kind != graph.EdgeReExports {
			return nil
		}
		// Imports feed their own caller's reachability; they can also be
		// attributed to held endpoints. Re-exports can traverse foreign
		// barrels. Before the cut we conservatively activate across repos.
		return emit(store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope)
	}
	repo, name, receiver, role, _ := rebuildGuardSite(e, source)
	if name == "" {
		return nil
	}
	if role != "" {
		if err := emit(store_pebble.RebuildRelationName, rebuildGuardReceiverKey(repo, receiver)); err != nil {
			return err
		}
	}
	return emit(store_pebble.RebuildRelationGuardReexport, store_pebble.RebuildRelationGuardScope)
}

// A held receiver type has a direct one-hop effect on the lone-member guard.
func rebuildRelationGuardBridge(bridge store_pebble.RebuildRelationClosureBridge, e *graph.Edge, source, _ *graph.Node) error {
	repo, name, receiver, role, languages := rebuildGuardSite(e, source)
	if name == "" {
		return nil
	}
	for _, language := range languages {
		if role != "" {
			if err := bridge(store_pebble.RebuildRelationName, rebuildGuardReceiverKey(repo, receiver), store_pebble.RebuildRelationName, rebuildGuardCandidateKey(repo, language, role, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Eligibility is independent of held import activation. Only real selected
// guard sites can nominate candidates by their native repo/language/name.
func rebuildRelationGuardEligible(e *graph.Edge, source *graph.Node, mark func(string) error) error {
	repo, name, _, _, languages := rebuildGuardSite(e, source)
	if name == "" {
		return nil
	}
	bare := !strings.HasPrefix(graph.UnresolvedName(e.To), "*.")
	for _, language := range languages {
		if err := mark(rebuildGuardCandidateKey(repo, language, "callable", name)); err != nil {
			return err
		}
		if bare && isJSTSPath(e.FilePath) {
			if err := mark(rebuildGuardCandidateKey(repo, language, "web-value", name)); err != nil {
				return err
			}
		}
		if bare && e.Kind == graph.EdgeReferences {
			if err := mark(rebuildGuardCandidateKey(repo, language, "type", name)); err != nil {
				return err
			}
		}
	}
	return nil
}
