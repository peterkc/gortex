package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/stretchr/testify/require"
	"testing"
)

type authoredControlFixture struct {
	fakeController
	reports, resets int
	cause           error
}

func (c *authoredControlFixture) AuthoredReport(ctx context.Context, p AuthoredReportParams) (AuthoredReportResult, error) {
	c.reports++
	if err := ctx.Err(); err != nil {
		return AuthoredReportResult{}, err
	}
	return AuthoredReportResult{Root: p.Root, Data: json.RawMessage(`{"field":["complete","ordered"]}`)}, c.cause
}
func (c *authoredControlFixture) ResetAuthoredSavings(ctx context.Context, root string) (AuthoredReportResult, error) {
	c.resets++
	if err := ctx.Err(); err != nil {
		return AuthoredReportResult{}, err
	}
	return AuthoredReportResult{Root: root, Data: json.RawMessage(`{}`)}, c.cause
}
func TestAuthoredReportControlUsesExistingEnvelopeAndExplicitReset(t *testing.T) {
	controller := &authoredControlFixture{}
	server := New("", "test", nil)
	server.Controller = controller
	params, err := json.Marshal(AuthoredReportParams{Root: "canonical", Report: "receipt", Params: json.RawMessage(`{}`)})
	require.NoError(t, err)
	response := server.handleControl(t.Context(), nil, ControlRequest{Kind: ControlAuthoredReport, Params: params})
	require.True(t, response.OK)
	require.Equal(t, 1, controller.reports)
	require.Zero(t, controller.resets)
	var result AuthoredReportResult
	require.NoError(t, json.Unmarshal(response.Result, &result))
	require.Equal(t, "canonical", result.Root)
	require.JSONEq(t, `{"field":["complete","ordered"]}`, string(result.Data))
	response = server.handleControl(t.Context(), nil, ControlRequest{Kind: ControlAuthoredReset, Params: params})
	require.True(t, response.OK)
	require.Equal(t, 1, controller.resets)
	controller.cause = errors.New("retained native owner cause")
	response = server.handleControl(t.Context(), nil, ControlRequest{Kind: ControlAuthoredReport, Params: params})
	require.False(t, response.OK)
	require.Contains(t, response.ErrorMsg, controller.cause.Error())
	response = server.handleControl(t.Context(), nil, ControlRequest{Kind: ControlAuthoredReport, Params: json.RawMessage(`broken`)})
	require.False(t, response.OK)
	require.Equal(t, 2, controller.reports)
	old := &fakeController{}
	server.Controller = old
	response = server.handleControl(t.Context(), nil, ControlRequest{Kind: ControlAuthoredReport, Params: params})
	require.False(t, response.OK)
	require.Empty(t, old.trackCalls)
}
