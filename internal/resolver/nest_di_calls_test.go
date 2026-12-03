package resolver

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

type nestCandidateOrder struct {
	*graph.Graph
	reverse bool
}

func (s nestCandidateOrder) FindNodesByResolverNameScopes(scopes []graph.ResolverNameScope) ([]map[string][]*graph.Node, error) {
	hits, err := graph.FindNodesByResolverNameScopes(s.Graph, scopes)
	for _, scope := range hits {
		slices.SortFunc(scope["notify"], func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
		if s.reverse {
			slices.Reverse(scope["notify"])
		}
	}
	return hits, err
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
		name, providers, receiver, want            string
		reverse, unrelated, singleton, iface, self bool
	}{
		{name: "missing/email-first", want: placeholder},
		{name: "missing/sms-first", reverse: true, want: placeholder},
		{name: "closed", providers: emailBinding, reverse: true, want: email},
		{name: "conflicting/email-first", providers: emailBinding + ", " + smsBinding, want: placeholder},
		{name: "conflicting/sms-first", providers: smsBinding + ", " + emailBinding, reverse: true, want: placeholder},
		// Identical bindings name one class.
		{name: "duplicate-provider", providers: emailBinding + ",\n" + emailBinding, want: email},
		{name: "conflicting/single-eligible-method", providers: emailBinding + ", " + smsBinding, singleton: true, want: placeholder},
		{name: "unrelated-module", providers: emailBinding, unrelated: true},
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
			providers := tc.providers
			if tc.unrelated {
				providers = ""
				extract("src/unrelated.module.ts", `import { Module } from '@nestjs/common';
import { Notifier } from './notifier';
import { EmailNotifier } from './email.service';
@Module({ providers: [`+tc.providers+`] })
export class UnrelatedModule {}`)
			}
			extract("src/notifications.module.ts", `import { Module } from '@nestjs/common';
import { Notifier } from './notifier';
import { EmailNotifier } from './email.service';
import { SmsNotifier } from './sms.service';
import { NotificationsController } from './notifications.controller';
@Module({ controllers: [NotificationsController], providers: [`+providers+`] })
export class NotificationsModule {}`)

			callerID := caller + "::NotificationsController.send"
			New(nestCandidateOrder{Graph: g, reverse: tc.reverse}).ResolveAll()
			var got []string
			for _, edge := range g.GetOutEdges(callerID) {
				if edge.Kind == graph.EdgeCalls {
					got = append(got, edge.To)
				}
			}
			if tc.unrelated {
				t.Logf("repo-wide provider result: %s", strings.Join(got, ", "))
				return
			}
			require.Equal(t, []string{tc.want}, got)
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
