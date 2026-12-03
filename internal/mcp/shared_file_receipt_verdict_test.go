package mcp

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Given one row's get_callers outcome, its explain_change_impact result and
// the edit windows of the other rows, when the row is judged, then a moved
// answer (projection refusal, or a pending reply naming main.go without the
// own edge) is accepted as overlapped only when another edit's window touches
// the call, an exact answer is exact either way, and anything else fails.
func TestSharedReceiptJudgeAcceptsMovedAnswersOnlyUnderOverlap(t *testing.T) {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	requested, replied := base, base.Add(40*time.Millisecond)
	call := func(refusal string, exact int, pending bool) sharedReceiptCallers {
		return sharedReceiptCallers{requested: requested, replied: replied, refusal: refusal, exact: exact, pending: pending}
	}
	during := []sharedReceiptWindow{{from: requested.Add(10 * time.Millisecond), settled: replied.Add(time.Second)}}
	before := []sharedReceiptWindow{{from: requested.Add(-time.Second), settled: requested.Add(-time.Nanosecond)}}
	after := []sharedReceiptWindow{{from: replied.Add(time.Nanosecond), settled: replied.Add(time.Second)}}
	unsettled := []sharedReceiptWindow{{from: requested.Add(-time.Second)}}
	superseded, moved := projectionSuperseded.Error(), errProjectedSourceMoved.Error()
	for _, test := range []struct {
		name   string
		call   sharedReceiptCallers
		impact error
		others []sharedReceiptWindow
		want   sharedReceiptVerdict
	}{
		{"overlap and superseded refusal", call(superseded, 0, false), nil, during, sharedReceiptOverlapped},
		{"overlap and source-moved refusal", call(moved, 0, false), nil, during, sharedReceiptOverlapped},
		{"overlap and pending reply without the own edge", call("", 0, true), nil, during, sharedReceiptOverlapped},
		{"unsettled earlier edit and superseded refusal", call(superseded, 0, false), nil, unsettled, sharedReceiptOverlapped},
		{"no overlap and superseded refusal", call(superseded, 0, false), nil, before, sharedReceiptFailed},
		{"no overlap and source-moved refusal", call(moved, 0, false), nil, after, sharedReceiptFailed},
		{"no overlap and pending reply", call("", 0, true), nil, before, sharedReceiptFailed},
		{"no other edit and superseded refusal", call(superseded, 0, false), nil, nil, sharedReceiptFailed},
		{"overlap and exact answer", call("", 1, false), nil, during, sharedReceiptExact},
		{"overlap and exact pending answer", call("", 1, true), nil, during, sharedReceiptExact},
		{"no overlap and exact answer", call("", 1, false), nil, before, sharedReceiptExact},
		{"overlap and another refusal", call("store closed", 0, false), nil, during, sharedReceiptFailed},
		{"overlap and unlabelled empty reply", call("", 0, false), nil, during, sharedReceiptFailed},
		{"overlap and two own edges", call("", 2, false), nil, during, sharedReceiptFailed},
		{"overlap, refusal and missing impact row", call(superseded, 0, false), errors.New("own impact missing"), during, sharedReceiptFailed},
		{"exact answer and missing impact row", call("", 1, false), errors.New("own impact missing"), before, sharedReceiptFailed},
		{"overlap and transport failure", sharedReceiptCallers{requested: requested, replied: replied, err: errors.New("protocol error")}, nil, during, sharedReceiptFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := sharedReceiptJudge(test.call, test.impact, test.others)
			require.Equal(t, test.want, got)
			require.Equal(t, test.want == sharedReceiptFailed, err != nil, "%v", err)
		})
	}
}

// Given another edit's window that starts or ends exactly at the request or the
// reply, when overlap is checked, then the shared instant counts as overlap,
// and one nanosecond outside it does not.
func TestSharedReceiptOverlapBoundaries(t *testing.T) {
	base := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	call := sharedReceiptCallers{requested: base, replied: base.Add(40 * time.Millisecond)}
	for _, test := range []struct {
		name  string
		other sharedReceiptWindow
		want  bool
	}{
		{"starts at the reply", sharedReceiptWindow{from: call.replied, settled: call.replied.Add(time.Second)}, true},
		{"starts just after the reply", sharedReceiptWindow{from: call.replied.Add(time.Nanosecond), settled: call.replied.Add(time.Second)}, false},
		{"settles at the request", sharedReceiptWindow{from: call.requested.Add(-time.Second), settled: call.requested}, true},
		{"settles just before the request", sharedReceiptWindow{from: call.requested.Add(-time.Second), settled: call.requested.Add(-time.Nanosecond)}, false},
		{"spans the call", sharedReceiptWindow{from: call.requested.Add(-time.Second), settled: call.replied.Add(time.Second)}, true},
		{"never settled, started before", sharedReceiptWindow{from: call.requested.Add(-time.Second)}, true},
		{"never settled, starts after the reply", sharedReceiptWindow{from: call.replied.Add(time.Nanosecond)}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, sharedReceiptOverlap(call, []sharedReceiptWindow{test.other}))
		})
	}
}

// Given the verdicts of the idle and loaded populations, when the floor is
// checked, then it passes only when every idle row is exact and at least one
// loaded row is exact, so overlapped refusals cannot pass the test alone.
func TestSharedReceiptFloorRefusesRefusalOnlyPopulations(t *testing.T) {
	exact, overlapped := sharedReceiptExact, sharedReceiptOverlapped
	for _, test := range []struct {
		name         string
		idle, loaded []sharedReceiptVerdict
		ok           bool
	}{
		{"idle exact and one loaded exact", []sharedReceiptVerdict{exact, exact}, []sharedReceiptVerdict{overlapped, exact}, true},
		{"all exact", []sharedReceiptVerdict{exact, exact}, []sharedReceiptVerdict{exact, exact}, true},
		{"an overlapped idle row", []sharedReceiptVerdict{exact, overlapped}, []sharedReceiptVerdict{exact, exact}, false},
		{"every loaded row overlapped", []sharedReceiptVerdict{exact, exact}, []sharedReceiptVerdict{overlapped, overlapped}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := sharedReceiptFloor(test.idle, test.loaded)
			require.Equal(t, test.ok, err == nil, "%v", err)
		})
	}
}
