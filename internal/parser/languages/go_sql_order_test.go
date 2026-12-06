package languages

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
)

func TestGoSQL_MixedDriversUseFirstImportPath(t *testing.T) {
	src := `package foo

import (
	"database/sql"
	_ "github.com/mattn/go-sqlite3"
	_ "github.com/jackc/pgx/v5"
)

func Run(db *sql.DB) {
	_, _ = db.Query("SELECT id FROM users")
}
`
	var first string
	for i := range 64 {
		fix := runGoExtract(t, src)
		tables := fix.nodesByKind[graph.KindTable]
		if len(tables) != 1 {
			t.Fatalf("expected one SQL table, got %v", nodeIDs(tables))
		}
		if i == 0 {
			first = tables[0].ID
		}
		if got := tables[0].ID; got != first {
			t.Fatalf("SQL table ID changed on extraction %d: got %q, first %q", i+1, got, first)
		}
	}
	if want := "db::postgres::users"; first != want {
		t.Errorf("SQL table ID = %q, want %q", first, want)
	}
}
