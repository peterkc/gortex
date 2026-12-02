// Disposable Product observer. Record real mixed D72 answers, not the
// supported-only expected census. The comparator derives expected scopes
// independently from both input streams, live witnesses and sealed L rows.
package store_pebble

import (
	"context"
	"errors"
	"fmt"
)

func (s *Snapshot) W3BPlusCoverage(ctx context.Context) (map[string]any,error) {
	w, err := s.Publication()
	if err != nil { return nil,err }
	if (w.Stage != StageRelations && w.Stage != StageContracts && w.Stage != StageSearch) || w.Relations == nil || !w.Relations.IsolationChecked {
		return nil, fmt.Errorf("B+ coverage missing checked Relations witness: %s",w.Stage)
	}
	row := map[string]any{"witness":w}
	for _, q := range []struct{name string; langs, files []string}{
		{"all",[]string{},[]string{}},
		{"selected",[]string{"go","javascript","typescript"},[]string{}},
		{"selected_file",[]string{"go"},[]string{"internal/indexer/indexer.go"}},
	} {
		err := s.RequireRelationCoverageContext(ctx,q.langs,q.files)
		if readErr := errors.Join(ctx.Err(),s.ReadError()); readErr != nil { return nil,readErr }
		answer := map[string]any{"request_languages":q.langs,"request_files":q.files,"complete":err == nil}
		if err != nil {
			var partial *ErrLinksNotAvailable
			if !errors.As(err,&partial) { return nil,err }
			answer["error_type"],answer["languages"],answer["message"],answer["affected"] = "ErrLinksNotAvailable",partial.Languages,partial.Error(),partial.Affected
		} else if q.name == "all" { return nil,fmt.Errorf("B+ mixed all-language request did not refuse") }
		row[q.name] = answer
	}
	return row,nil
}
