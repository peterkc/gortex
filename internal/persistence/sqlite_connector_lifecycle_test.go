package persistence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/sqliteconn"
)

func TestSQLiteConnectorMalformedQueryCreatesNoDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rejected.sqlite")
	dsn := path + "?invalid=%zz"
	db, err := sqliteconn.Open(dsn)
	if db != nil {
		t.Cleanup(func() { require.NoError(t, db.Close()) })
	}
	require.Error(t, err)
	require.Nil(t, db)
	connector, err := sqliteconn.NewConnector(dsn)
	require.Error(t, err)
	require.Nil(t, connector)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "constructor refusal created database files")
}

func TestSQLiteConnectorOpenCloseReopenAndCleanup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lifecycle.sqlite")
	db, err := sqliteconn.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(t.Context(), `CREATE TABLE retained (id TEXT PRIMARY KEY, body TEXT NOT NULL)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO retained VALUES ('one', 'complete value')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.Zero(t, db.Stats().OpenConnections)
	require.Error(t, db.PingContext(t.Context()))

	reopened, err := sqliteconn.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var id, body string
	require.NoError(t, reopened.QueryRowContext(t.Context(), `SELECT id, body FROM retained`).Scan(&id, &body))
	require.Equal(t, "one", id)
	require.Equal(t, "complete value", body)
	require.NoError(t, reopened.Close())
	require.Zero(t, reopened.Stats().OpenConnections)
	require.Error(t, reopened.PingContext(t.Context()))
	require.NoError(t, os.RemoveAll(dir))
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
}
