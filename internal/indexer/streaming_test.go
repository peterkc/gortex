package indexer

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// streamProbeExtractor tags the file node differently on its byte Extract vs
// its streaming ExtractStream route, so a test can prove which path the
// indexer took.
type streamProbeExtractor struct{}

func (streamProbeExtractor) Language() string     { return "streamprobe" }
func (streamProbeExtractor) Extensions() []string { return []string{".streamprobe"} }

func (streamProbeExtractor) Extract(filePath string, _ []byte) (*parser.ExtractionResult, error) {
	return &parser.ExtractionResult{Nodes: []*graph.Node{{
		ID: filePath, Kind: graph.KindFile, FilePath: filePath,
		Meta: map[string]any{"via": "bytes"},
	}}}, nil
}

func (streamProbeExtractor) ExtractStream(filePath string, _ io.ReaderAt, size int64, emit func(*graph.Node, []*graph.Edge)) error {
	emit(&graph.Node{
		ID: filePath, Kind: graph.KindFile, FilePath: filePath,
		Meta: map[string]any{"via": "stream", "size_bytes": int(size)},
	}, nil)
	return nil
}

// TestBulkIndexPrefersStreamingExtractor verifies the bulk worker takes the
// StreamingExtractor route (file read by handle, one unit at a time) rather
// than the byte Extract path when an extractor offers both.
func TestBulkIndexPrefersStreamingExtractor(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "doc.streamprobe"), "irrelevant content body")

	g := graph.New()
	reg := parser.NewRegistry()
	reg.Register(streamProbeExtractor{})
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err := idx.Index(dir)
	require.NoError(t, err)

	var fileNode *graph.Node
	for _, n := range g.AllNodes() {
		if n.Kind == graph.KindFile && filepath.Base(n.FilePath) == "doc.streamprobe" {
			fileNode = n
			break
		}
	}
	require.NotNil(t, fileNode, "the .streamprobe file must be indexed")
	require.Equal(t, "stream", fileNode.Meta["via"],
		"indexer must take the StreamingExtractor route, not the byte Extract path")
}

// TestExtractStreamingHelper checks the helper opens the file by handle and
// passes the on-disk size through from Stat.
func TestExtractStreamingHelper(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.streamprobe")
	require.NoError(t, os.WriteFile(p, []byte("hello"), 0o644))

	idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
	res, err := idx.extractStreaming(streamProbeExtractor{}, walkedFile{path: p}, "x.streamprobe")
	require.NoError(t, err)
	require.Len(t, res.Nodes, 1)
	require.Equal(t, "stream", res.Nodes[0].Meta["via"])
	require.Equal(t, 5, res.Nodes[0].Meta["size_bytes"], "size passed from the file handle's Stat")
}

// corpusStreamProbe requires the native parser to see the same ReaderAt as the
// corpus hook and reads beyond the old fixture snapshot cap.
type corpusStreamProbe struct {
	streamProbeExtractor
	file  *os.File
	calls int
}

func (p *corpusStreamProbe) ExtractStream(path string, r io.ReaderAt, size int64, emit func(*graph.Node, []*graph.Edge)) error {
	p.calls++
	if r != p.file {
		return fmt.Errorf("native parser got a different reader")
	}
	var tail [1]byte
	if _, err := r.ReadAt(tail[:], size-1); err != nil {
		return err
	}
	if tail[0] != 'y' {
		return fmt.Errorf("native parser got unexpected tail byte %q", tail[0])
	}
	return p.streamProbeExtractor.ExtractStream(path, r, size, emit)
}

func TestRebuildEvidenceCorpusStream(t *testing.T) {
	for _, name := range []string{"native", "replay", "wrong reader", "duplicate", "hook error", "path mismatch", "replaced path", "fixture cap"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			const path = "x.streamprobe"
			p := filepath.Join(dir, path)
			body := strings.Repeat("x", 4<<10) + "y"
			require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
			info, err := os.Stat(p)
			require.NoError(t, err)
			wf := walkedFile{path: p, size: info.Size(), mtimeNano: info.ModTime().UnixNano()}

			idx := New(graph.New(), parser.NewRegistry(), config.Default().Index, zap.NewNop())
			idx.rootPath = dir
			probe := &corpusStreamProbe{}
			replayed := &parser.ExtractionResult{Nodes: []*graph.Node{{ID: path}}}
			idx.rebuildEvidenceCorpusStream = func(gotPath string, gotWF walkedFile, f *os.File, extract func(io.ReaderAt) (*parser.ExtractionResult, error)) (*parser.ExtractionResult, error) {
				require.Equal(t, path, gotPath)
				require.Equal(t, wf, gotWF)
				probe.file = f
				// Attempt a write only on this disposable test fixture. A
				// future accidental O_RDWR open must fail this assertion.
				_, err := f.WriteAt([]byte("x"), 0)
				require.Error(t, err)
				switch name {
				case "replay":
					return replayed, nil
				case "wrong reader":
					_, err := extract(strings.NewReader(body))
					require.Error(t, err)
					_, err = extract(f)
					require.Error(t, err)
					return replayed, nil // cannot hide the rejected callback
				case "hook error":
					return replayed, fmt.Errorf("manifest mismatch")
				}
				facts, err := extract(f)
				require.NoError(t, err)
				switch name {
				case "duplicate":
					_, err := extract(f)
					require.Error(t, err)
				case "replaced path":
					require.NoError(t, os.Rename(p, p+".old"))
					require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
					require.NoError(t, os.Chtimes(p, info.ModTime(), info.ModTime()))
				}
				return facts, nil
			}
			if name == "fixture cap" {
				idx.rebuildEvidenceCorpusStream = nil
				idx.rebuildEvidenceStream = func(string, walkedFile, [32]byte, func() (*parser.ExtractionResult, error)) (*parser.ExtractionResult, error) {
					t.Fatal("large file reached the bounded fixture hook")
					return nil, nil
				}
			}
			relPath := path
			if name == "path mismatch" {
				relPath = "wrong.streamprobe"
			}
			facts, err := idx.extractStreaming(probe, wf, relPath)
			switch name {
			case "native":
				require.NoError(t, err)
				require.Len(t, facts.Nodes, 1)
				require.Equal(t, path, facts.Nodes[0].ID)
				require.Equal(t, "stream", facts.Nodes[0].Meta["via"])
				require.Equal(t, len(body), facts.Nodes[0].Meta["size_bytes"])
				require.Equal(t, 1, probe.calls)
			case "replay":
				require.NoError(t, err)
				require.Same(t, replayed, facts)
				require.Zero(t, probe.calls)
			default:
				require.Error(t, err)
				require.Nil(t, facts)
				if name == "duplicate" || name == "replaced path" {
					require.Equal(t, 1, probe.calls)
				} else {
					require.Zero(t, probe.calls)
				}
			}
		})
	}
}
