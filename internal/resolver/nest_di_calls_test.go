package resolver

import (
	"cmp"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

type nestCandidateOrder struct {
	*graph.Graph
	reverse     bool
	moduleReads atomic.Int32
}

func (s *nestCandidateOrder) FindNodesByResolverNameScopes(scopes []graph.ResolverNameScope) ([]map[string][]*graph.Node, error) {
	hits, err := graph.FindNodesByResolverNameScopes(s.Graph, scopes)
	for _, scope := range hits {
		slices.SortFunc(scope["notify"], func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
		if s.reverse {
			slices.Reverse(scope["notify"])
		}
	}
	return hits, err
}

func (s *nestCandidateOrder) RepoNodesByKindsWithMetaKey(repo, workspace string, kinds []graph.NodeKind, key string) []*graph.Node {
	if key == "nest_module" {
		s.moduleReads.Add(1)
	}
	return s.Graph.RepoNodesByKindsWithMetaKey(repo, workspace, kinds, key)
}

func TestResolveMethodCall_NestConstructorInjection(t *testing.T) {
	const (
		caller       = "src/notifications.controller.ts"
		email        = "src/email.service.ts::EmailNotifier.notify"
		placeholder  = "unresolved::*.notify"
		emailBinding = "{ provide: Notifier, useClass: EmailNotifier }"
		smsBinding   = "{ provide: Notifier, useClass: SmsNotifier }"
	)
	for _, tc := range []struct {
		name, providers, receiver, want string
		scope                           string
		reverse, singleton, iface, self bool
	}{
		{name: "missing/email-first", want: placeholder},
		{name: "missing/sms-first", reverse: true, want: placeholder},
		{name: "closed", providers: emailBinding, reverse: true, want: email},
		{name: "module-projection-cache", providers: emailBinding, want: email},
		{name: "conflicting/email-first", providers: emailBinding + ", " + smsBinding, want: placeholder},
		{name: "conflicting/sms-first", providers: smsBinding + ", " + emailBinding, reverse: true, want: placeholder},
		// Identical bindings name one class.
		{name: "duplicate-provider", providers: emailBinding + ",\n" + emailBinding, want: email},
		{name: "conflicting/single-eligible-method", providers: emailBinding + ", " + smsBinding, singleton: true, want: placeholder},
		{name: "unrelated-module", scope: "unrelated", want: placeholder},
		{name: "own-module-with-decoy", scope: "own", providers: emailBinding, want: email},
		{name: "imported-module-with-decoy", scope: "imported", want: email},
		{name: "imported-private-provider", scope: "private", want: placeholder},
		{name: "global-module-with-decoy", scope: "global", want: email},
		{name: "unknown-module", scope: "unknown", want: email},
		{name: "forward-ref-module", scope: "forward-ref", want: email},
		{name: "concrete-receiver", receiver: "EmailNotifier", reverse: true, want: email},
		{name: "own-method", self: true, want: caller + "::NotificationsController.notify"},
		{name: "single-implementation", singleton: true, iface: true, want: email},
		{name: "interface-with-two-implementations", iface: true, want: placeholder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := graph.New()
			extractor := languages.NewTypeScriptExtractor()
			extract := func(path, code string) {
				t.Helper()
				result, err := extractor.Extract(path, []byte(code))
				require.NoError(t, err)
				for _, n := range result.Nodes {
					g.AddNode(n)
				}
				for _, e := range result.Edges {
					g.AddEdge(e)
				}
			}
			token := "export abstract class Notifier { abstract notify(): void; }"
			heritage := "extends"
			if tc.iface {
				token, heritage = "export interface Notifier { notify(): void; }", "implements"
			}
			extract("src/notifier.ts", token)
			extract("src/email.service.ts", `import { Notifier } from './notifier';
export class EmailNotifier `+heritage+` Notifier { notify() {} }`)
			if !tc.singleton {
				extract("src/sms.service.ts", `import { Notifier } from './notifier';
export class SmsNotifier `+heritage+` Notifier { notify() {} }`)
			}
			receiver := tc.receiver
			if receiver == "" {
				receiver = "Notifier"
			}
			body := "send() { this.notifier.notify(); }"
			if tc.name == "module-projection-cache" {
				body += "\npreview() { this.notifier.notify(); }"
			}
			if tc.self {
				body = "send() { this.notify(); }\nnotify() {}"
			}
			extract(caller, `import { Controller } from '@nestjs/common';
import { Notifier } from './notifier';
import { EmailNotifier } from './email.service';
@Controller('notifications')
export class NotificationsController {
  constructor(private readonly notifier: `+receiver+`) {}
  `+body+`
}`)
			imports := ""
			if tc.scope == "imported" || tc.scope == "private" || tc.scope == "forward-ref" {
				imports = "import { NotificationProviders as EmailModule } from './providers.module';\n"
			}
			if tc.scope != "unknown" {
				moduleImports := ""
				if imports != "" {
					moduleImports = "imports: [EmailModule], "
					if tc.scope == "forward-ref" {
						imports += "import { forwardRef } from '@nestjs/common';\n"
						moduleImports = "imports: [forwardRef(() => EmailModule)], "
					}
				}
				extract("src/notifications.module.ts", `import { Module } from '@nestjs/common';
import { Notifier } from './notifier';
import { EmailNotifier } from './email.service';
import { SmsNotifier } from './sms.service';
import { NotificationsController } from './notifications.controller';
`+imports+`@Module({ `+moduleImports+`controllers: [NotificationsController], providers: [`+tc.providers+`] })
export class NotificationsModule {}`)
			}
			if tc.scope != "" && tc.scope != "own" {
				global, exports := "", "Notifier"
				if tc.scope == "global" {
					global = "@Global()\n"
				}
				if tc.scope == "private" {
					exports = ""
				}
				extract("src/providers.module.ts", `import { Module, Global } from '@nestjs/common';
import { Notifier } from './notifier';
import { EmailNotifier } from './email.service';
`+global+`@Module({ providers: [`+emailBinding+`], exports: [`+exports+`] })
export class NotificationProviders {}`)
			}
			if tc.scope == "own" || tc.scope == "imported" || tc.scope == "global" {
				extract("src/decoy.module.ts", `import { Module } from '@nestjs/common';
import { Notifier } from './notifier';
import { SmsNotifier } from './sms.service';
@Module({ providers: [`+smsBinding+`], exports: [Notifier] })
export class DecoyModule {}`)
			}

			callerID := caller + "::NotificationsController.send"
			store := &nestCandidateOrder{Graph: g, reverse: tc.reverse}
			r := New(store)
			r.ResolveAll()
			calls := func(id string) []string {
				var targets []string
				for _, edge := range g.GetOutEdges(id) {
					if edge.Kind == graph.EdgeCalls {
						targets = append(targets, edge.To)
					}
				}
				return targets
			}
			require.Equal(t, []string{tc.want}, calls(callerID))
			if tc.name == "module-projection-cache" {
				require.Equal(t, []string{email}, calls(caller+"::NotificationsController.preview"))
				require.Equal(t, int32(1), store.moduleReads.Load(), "two calls in one pass must share the module read")
				g.AddEdge(&graph.Edge{From: callerID, To: placeholder, Kind: graph.EdgeCalls, FilePath: caller, Line: 100,
					Meta: map[string]any{"receiver_type": "Notifier", "nest_constructor_receiver": true}})
				r.ResolveAll()
				require.Equal(t, []string{email, email}, calls(callerID))
				require.Equal(t, int32(2), store.moduleReads.Load(), "the next pass must read again")
			}
		})
	}
}

func TestResolveMethodCall_PythonTypedLocalityFallback(t *testing.T) {
	g := graph.New()
	const file = "app.py"
	g.AddNode(&graph.Node{ID: file + "::caller", Name: "caller", Kind: graph.KindFunction, FilePath: file, Language: "python"})
	g.AddNode(&graph.Node{ID: file + "::Task.run", Name: "run", Kind: graph.KindMethod, FilePath: file, Language: "python", Meta: map[string]any{"receiver": "Task"}})
	call := &graph.Edge{From: file + "::caller", To: "unresolved::*.run", Kind: graph.EdgeCalls, FilePath: file, Line: 2, Meta: map[string]any{"receiver_type": "Unknown"}}
	g.AddEdge(call)
	New(g).ResolveAll()
	require.Equal(t, file+"::Task.run", call.To)
}
