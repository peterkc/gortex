// W3 disposable native observer. Never copy to the source branch.
package store_sqlite

import (
	"context"
	"fmt"
)

// W3K3Integrity checks the live read handle during a synchronous graph cut.
// It neither opens a database path nor touches a copied receipt.
func (s *Store) W3K3Integrity(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return err
		}
		n++
		if n != 1 || result != "ok" {
			return fmt.Errorf("K3 SQLite integrity_check row %d: %q", n, result)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("K3 SQLite integrity_check returned no rows")
	}
	return rows.Close()
}
