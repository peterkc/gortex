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

func rebuildGuardReexportKey(repo string) string {
	return "guard-reexport\x00" + repo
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
	} else if (n.Kind == graph.KindVariable || n.Kind == graph.KindConstant) && n.ID == n.FilePath+"::"+n.Name && !graph.IsReExportNode(n) {
		// The ordinary web call resolver can nominate a unique value callee.
		roles = append(roles, "web-value")
	}
	for _, role := range roles {
		kind := store_pebble.RebuildRelationName
		if role == "callable" || role == "web-value" {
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
		if e.Kind != graph.EdgeReExports {
			return nil
		}
		// The raw source places the held re-export in its repository. A
		// foreign destination alone does not make its repo a barrel owner.
		repo := ""
		if source != nil {
			repo = source.RepoPrefix
		}
		return emit(store_pebble.RebuildRelationGuardReexport, rebuildGuardReexportKey(repo))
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
	return emit(store_pebble.RebuildRelationGuardReexport, rebuildGuardReexportKey(repo))
}

// Each bridge starts at an original held seed, never a propagated one. This
// nominates incoming rows for exact guard candidate names without following
// re-export paths or modifying the live resolver's binding.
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
		input := rebuildGuardReexportKey(repo)
		if err := bridge(store_pebble.RebuildRelationGuardReexport, input, store_pebble.RebuildRelationGuardReexport, rebuildGuardCandidateKey(repo, language, "callable", name)); err != nil {
			return err
		}
		if isJSTSPath(e.FilePath) && !strings.HasPrefix(graph.UnresolvedName(e.To), "*.") {
			if err := bridge(store_pebble.RebuildRelationGuardReexport, input, store_pebble.RebuildRelationGuardReexport, rebuildGuardCandidateKey(repo, language, "web-value", name)); err != nil {
				return err
			}
		}
	}
	return nil
}
