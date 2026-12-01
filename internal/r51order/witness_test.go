package r51order

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestR51OrderSaveTransport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("R51_ORDER_OUT", dir)
	arm := Arm{Route: "transport-fixture", Order: []string{"a", "b"}}
	var log []string
	emit := func(line string) { log = append(log, line) }
	save(t, "transport", "forward", arm, emit)
	require.Empty(t, log, "explicit directory must not emit frames")
	raw, err := os.ReadFile(filepath.Join(dir, "transport-forward.json"))
	require.NoError(t, err)
	require.Equal(t, `{"schema":"r51-focused-order/v1","native_commit":"511e5b3c87bcdad2aebbc1df98d5ca69ceb01ec5","product_commit":"019f9b9cb3d94b32d2b26f96cd4143c39c6b5e8c","fixture":"transport","arm":"forward","route":"transport-fixture","input":null,"order":["a","b"],"trace":null,"after":null,"outcome":null}`+"\n", string(raw))

	require.NoError(t, os.Unsetenv("R51_ORDER_OUT"))
	save(t, "transport", "forward", arm, emit)
	require.Len(t, log, 1)
	fields := strings.Fields(log[0])
	require.Len(t, fields, 5)
	require.Equal(t, []string{"R51_ORDER_V1", "transport-forward.json", fmt.Sprintf("%x", sha256.Sum256(raw)), "1/1"}, fields[:4])
	data, err := base64.StdEncoding.DecodeString(fields[4])
	require.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	got, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Equal(t, raw, got)
}
