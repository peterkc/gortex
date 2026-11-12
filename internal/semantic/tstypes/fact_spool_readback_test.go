package tstypes

import (
	"context"
	"fmt"
)

// Native readbacks for pin-existing tests. These do not extend production APIs.
func countFactRows(spool *factSpool, family string) (int, error) {
	count := 0
	upper := string(byte(factClassCount))
	if family != "" {
		upper = string(family[0] + 1)
	}
	err := spool.walk(context.Background(), family, upper, func(*factRun) (bool, error) { count++; return false, nil })
	return count, err
}

type factClassReadRows struct {
	classes  []int
	payloads [][]byte
	index    int
}

func readFactClasses(spool *factSpool, file string) (*factClassReadRows, error) {
	rows := &factClassReadRows{index: -1}
	for class := classImports; class < factClassCount; class++ {
		key := string(byte(class)) + file
		if err := spool.walk(context.Background(), key, key+"\x00", func(run *factRun) (bool, error) {
			payload, err := run.bytes()
			if err != nil {
				return false, err
			}
			rows.classes = append(rows.classes, int(class))
			rows.payloads = append(rows.payloads, payload)
			return true, nil
		}); err != nil {
			return nil, err
		}
	}
	return rows, nil
}
func (r *factClassReadRows) Next() bool { r.index++; return r.index < len(r.classes) }
func (r *factClassReadRows) Scan(class *int, payload *[]byte) error {
	if r.index < 0 || r.index >= len(r.classes) {
		return fmt.Errorf("fact row not selected")
	}
	*class = r.classes[r.index]
	*payload = r.payloads[r.index]
	return nil
}
func (r *factClassReadRows) Err() error   { return nil }
func (r *factClassReadRows) Close() error { return nil }
