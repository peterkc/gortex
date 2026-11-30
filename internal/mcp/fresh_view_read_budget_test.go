package mcp

import (
	"context"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

// gtx-csl: the private projected-source budget covers the read, not view
// resolution or the freshness wait before it.

// startedBudgetAfter starts f's request budget the way the middleware does,
// then spends spent before the registered call binds its view.
func startedBudgetAfter(f *cleanLinkedSourceFixture, spent time.Duration) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		req := mcplib.CallToolRequest{}
		req.Params.Name = "read"
		req.Params.Arguments = map[string]any{"operation": "source", "target": map[string]any{"symbol": "repo/main.go::" + f.symbol}}
		started := ctx
		_, _ = f.srv.withProjectedSourceReadBudget(func(ctx context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			started = ctx
			return nil, nil
		})(ctx, req)
		time.Sleep(spent)
		return started
	}
}

// Given a clean linked root whose indexed bytes match, when the request spends
// more than the budget before its view is bound, then the read still returns
// the source: the budget restarts once the view is bound.
func TestCleanLinkedSourceBudgetStartsAfterViewBinding(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	f.prepare = startedBudgetAfter(f, projectedReadBudget+20*time.Millisecond)
	result := f.call(t, f.roots[1], 601)
	require.False(t, result.IsError, resultText(result))
	require.Contains(t, extractTextResult(t, result)["source"], `return "clean"`, "pending instead of source: %s", resultText(result))
	require.Empty(t, f.observed["deferred_files"])
}

// Given a deadline the request inherited that is already shorter than the
// budget, when the budget restarts after view binding, then the inherited
// deadline still wins: the read is pending, as before the restart.
func TestCleanLinkedSourceInheritedDeadlineCapsRestartedBudget(t *testing.T) {
	selectedProjectionRegistry(t)
	f := newCleanLinkedSourceFixture(t)
	f.prepare = func(ctx context.Context) context.Context {
		return context.WithValue(ctx, projectedSourceDeadlineKey{}, time.Now().Add(-time.Millisecond))
	}
	result := f.call(t, f.roots[1], 602)
	require.NotContains(t, resultText(result), `return \"clean\"`)
	body := extractTextResult(t, result)
	require.Equal(t, "pending", body["source_state"])
	require.Equal(t, "external_write", body["source_reason"])
}

// Given a request whose budget restarted once, when a retry or nested call
// restarts it again later, then every attempt keeps the first restarted
// deadline instead of gaining a new budget. An allowance the caller supplied
// keeps the caller's deadline.
func TestRestartedProjectedSourceBudgetIsSharedByAttempts(t *testing.T) {
	allowance := &projectedSourceAllowance{tool: "get_symbol_source", restartable: true}
	ctx := context.WithValue(t.Context(), projectedSourceAllowanceKey{}, allowance)
	first, _ := restartProjectedSourceBudget(ctx).Value(projectedSourceDeadlineKey{}).(time.Time)
	time.Sleep(5 * time.Millisecond)
	second, _ := restartProjectedSourceBudget(ctx).Value(projectedSourceDeadlineKey{}).(time.Time)
	require.False(t, first.IsZero())
	require.Equal(t, first, second)
	_, present := restartProjectedSourceBudget(t.Context()).Value(projectedSourceDeadlineKey{}).(time.Time)
	require.False(t, present, "no allowance, no private deadline")
	supplied := time.Now().Add(time.Second)
	ctx = context.WithValue(t.Context(), projectedSourceDeadlineKey{}, supplied)
	ctx = context.WithValue(ctx, projectedSourceAllowanceKey{}, &projectedSourceAllowance{tool: "get_symbol_source"})
	kept, _ := restartProjectedSourceBudget(ctx).Value(projectedSourceDeadlineKey{}).(time.Time)
	require.Equal(t, supplied, kept, "a caller-supplied allowance keeps its deadline")
}
