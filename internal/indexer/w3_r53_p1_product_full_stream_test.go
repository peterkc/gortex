// Disposable R53 P1 transport of the original Product N/E streams.
package indexer

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

const (
	w3R53P1FullMaxBytes = 64 << 20
	w3R53P1FullMaxGzip  = 4 << 20
	w3R53P1FullMaxRows  = 100_000
	// 3,000 compressed bytes make 4,000 base64 characters without padding.
	w3R53P1FullChunkBytes = 3000
	w3R53P1FullMaxChunks  = (w3R53P1FullMaxGzip + w3R53P1FullChunkBytes - 1) / w3R53P1FullChunkBytes
)

// Receipt from the original selected-row read of the same immutable cut file.
type w3R53P1FullCut struct {
	cut  string
	rows int
	sha  string
}

func (c w3R53P1FullCut) export(dir string) (err error) {
	f, err := os.Open(filepath.Join(dir, c.cut+".ndjson"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return c.write(os.Stdout, f)
}

type w3R53P1GzipBuffer struct {
	bytes.Buffer
}

func (b *w3R53P1GzipBuffer) Write(p []byte) (int, error) {
	if len(p) > w3R53P1FullMaxGzip-b.Len() {
		return 0, fmt.Errorf("compressed cut exceeds %d bytes", w3R53P1FullMaxGzip)
	}
	return b.Buffer.Write(p)
}

func (c w3R53P1FullCut) write(dst io.Writer, raw io.Reader) error {
	if c.rows < 1 || c.rows > w3R53P1FullMaxRows {
		return fmt.Errorf("invalid selected-reader row count: %d", c.rows)
	}
	// Do not marshal rows again. Preserve all fields, including the original
	// decimal confidence bits, metadata, field presence and row order.
	var compressed w3R53P1GzipBuffer
	z := gzip.NewWriter(&compressed)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, z), io.LimitReader(raw, w3R53P1FullMaxBytes+1))
	if err := errors.Join(err, z.Close()); err != nil {
		return err
	}
	if n < 1 || n > w3R53P1FullMaxBytes {
		return fmt.Errorf("invalid cut byte count: %d", n)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != c.sha {
		return fmt.Errorf("cut SHA-256 %s differs from selected-reader SHA-256 %s", got, c.sha)
	}
	data := compressed.Bytes()
	chunks := (len(data) + w3R53P1FullChunkBytes - 1) / w3R53P1FullChunkBytes
	if chunks < 1 || chunks > w3R53P1FullMaxChunks {
		return fmt.Errorf("invalid cut chunk count: %d", chunks)
	}
	if _, err := fmt.Fprintf(dst, "R53_P1_FULL_STREAM scope=product cut=%s bytes=%d rows=%d sha256=%s gzip_bytes=%d chunks=%d\n", c.cut, n, c.rows, c.sha, len(data), chunks); err != nil {
		return err
	}
	for i := range chunks {
		start := i * w3R53P1FullChunkBytes
		chunk := data[start:min(start+w3R53P1FullChunkBytes, len(data))]
		if _, err := fmt.Fprintf(dst, "R53_P1_FULL_CHUNK product %s %d %s\n", c.cut, i, base64.StdEncoding.EncodeToString(chunk)); err != nil {
			return err
		}
	}
	return nil
}

func w3R53P1TestFullStream(t *testing.T) {
	noise := make([]byte, 8000)
	_, err := rand.NewChaCha8([32]byte{1}).Read(noise)
	require.NoError(t, err)
	meta := base64.StdEncoding.EncodeToString(noise)
	raw := fmt.Sprintf("[\"N\",\"n\",{\"id\":\"n\",\"kind\":\"file\",\"meta\":{\"sample\":%q,\"empty\":[],\"none\":null}}]\n"+
		"[\"E\",[\"n\",\"calls\",\"n\",\"f.go\",5],{\"confidence_bits\":9223372036854775808,\"meta\":{\"large\":9007199254740993}}]\n", meta)
	c := w3R53P1FullCut{cut: "raw-admission", rows: 2, sha: fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))}

	t.Run("complete", func(t *testing.T) {
		var log bytes.Buffer
		require.NoError(t, c.write(&log, strings.NewReader(raw)))
		lines := strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n")
		require.Greater(t, len(lines), 2, "exercise a multi-chunk member")
		var zipped bytes.Buffer
		for i, line := range lines[1:] {
			prefix := fmt.Sprintf("R53_P1_FULL_CHUNK product raw-admission %d ", i)
			require.True(t, strings.HasPrefix(line, prefix))
			encoded := strings.TrimPrefix(line, prefix)
			if i < len(lines)-2 {
				require.Len(t, encoded, 4000)
			} else {
				require.NotEmpty(t, encoded)
				require.LessOrEqual(t, len(encoded), 4000)
			}
			chunk, err := base64.StdEncoding.Strict().DecodeString(encoded)
			require.NoError(t, err)
			zipped.Write(chunk)
		}
		require.Equal(t, fmt.Sprintf("R53_P1_FULL_STREAM scope=product cut=raw-admission bytes=%d rows=2 sha256=%s gzip_bytes=%d chunks=%d",
			len(raw), c.sha, zipped.Len(), len(lines)-1), lines[0])
		z, err := gzip.NewReader(&zipped)
		require.NoError(t, err)
		z.Multistream(false)
		got, err := io.ReadAll(z)
		require.NoError(t, err)
		require.NoError(t, z.Close())
		require.Zero(t, zipped.Len(), "single gzip member with no trailing bytes")
		require.Equal(t, raw, string(got))
	})

	t.Run("refusal-before-header", func(t *testing.T) {
		var log bytes.Buffer
		injected := errors.New("injected read failure")
		require.ErrorIs(t, c.write(&log, iotest.ErrReader(injected)), injected)
		require.ErrorContains(t, c.write(&log, strings.NewReader(raw+"\n")), "differs from selected-reader SHA-256")
		tooMany := c
		tooMany.rows = w3R53P1FullMaxRows + 1
		require.ErrorContains(t, tooMany.write(&log, strings.NewReader(raw)), "invalid selected-reader row count")
		file, err := os.CreateTemp(t.TempDir(), "oversize")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, file.Close()) })
		require.NoError(t, file.Truncate(w3R53P1FullMaxBytes+1))
		require.ErrorContains(t, c.write(&log, file), "invalid cut byte count")
		// A deterministic stream of incompressible input reaches the gzip cap.
		require.ErrorContains(t, c.write(&log, io.LimitReader(rand.NewChaCha8([32]byte{2}), w3R53P1FullMaxGzip+1)), "compressed cut exceeds")
		require.Zero(t, log.Len())
		require.ErrorIs(t, c.export(t.TempDir()), os.ErrNotExist)
	})
}
