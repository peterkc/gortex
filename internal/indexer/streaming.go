package indexer

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
)

// extractStreaming runs a StreamingExtractor over a file by handle so the whole
// file is never read into memory. It opens the file as an io.ReaderAt, hands it
// to the extractor with an emit sink that accumulates the produced nodes/edges,
// and recovers any per-document panic (mirroring safeExtract) so a malformed
// asset isolates to a failed file rather than crashing the pass.
func (idx *Indexer) extractStreaming(se parser.StreamingExtractor, wf walkedFile, relPath string) (res *parser.ExtractionResult, err error) {
	releaseLifecycle, admissionErr := idx.extractionLifecycle.admit()
	if admissionErr != nil {
		return nil, admissionErr
	}
	defer releaseLifecycle()

	f, oerr := os.Open(wf.path)
	if oerr != nil {
		return nil, oerr
	}
	defer func() { _ = f.Close() }()
	fi, serr := f.Stat()
	if serr != nil {
		return nil, serr
	}

	res = &parser.ExtractionResult{}
	defer func() {
		if rec := recover(); rec != nil {
			res = nil
			err = fmt.Errorf("streaming extractor panicked on %s: %v", relPath, rec)
		}
	}()

	emit := func(n *graph.Node, edges []*graph.Edge) {
		if n != nil {
			res.Nodes = append(res.Nodes, n)
		}
		if len(edges) > 0 {
			res.Edges = append(res.Edges, edges...)
		}
	}
	if replay := idx.rebuildEvidenceCorpusStream; replay != nil {
		// Corpus-only evidence. The caller must own an immutable checkout and
		// verify the manifest hash of this exact read-only handle before and
		// after replay/extraction. Stat checks alone cannot prove immutability.
		if idx.rebuildEvidenceStream != nil || relPath != idx.relKey(wf.path) {
			return nil, fmt.Errorf("rebuild evidence corpus stream hook/path mismatch: %s", relPath)
		}
		check := func() error {
			opened, err := f.Stat()
			if err != nil {
				return err
			}
			named, err := os.Lstat(wf.path)
			if err != nil {
				return err
			}
			if !opened.Mode().IsRegular() || !named.Mode().IsRegular() ||
				!os.SameFile(fi, opened) || !os.SameFile(opened, named) ||
				opened.Size() != wf.size || opened.ModTime().UnixNano() != wf.mtimeNano {
				return fmt.Errorf("rebuild evidence corpus stream changed path/version: %s", relPath)
			}
			return nil
		}
		if err := check(); err != nil {
			return nil, err
		}
		var called bool
		var extractErr error
		facts, err := replay(relPath, wf, f, func(reader io.ReaderAt) (*parser.ExtractionResult, error) {
			if called || reader != f {
				called = true
				extractErr = fmt.Errorf("rebuild evidence corpus stream requires one extraction from its opened handle: %s", relPath)
				return nil, extractErr
			}
			called = true
			extractErr = se.ExtractStream(relPath, f, fi.Size(), emit)
			if extractErr != nil {
				return nil, extractErr
			}
			return res, nil
		})
		if err != nil {
			return nil, err
		}
		if extractErr != nil {
			return nil, extractErr
		}
		if facts == nil {
			return nil, fmt.Errorf("rebuild evidence corpus stream missing facts: %s", relPath)
		}
		if err := check(); err != nil {
			return nil, err
		}
		return facts, nil
	}
	if replay := idx.rebuildEvidenceStream; replay != nil {
		// Bounded disposable fixture only. Hash the bytes from this admitted
		// handle, then give ExtractStream exactly those bytes as a ReaderAt.
		// A rename or in-place write cannot swap bytes after the receipt check.
		const maxFixtureStreamBytes = 4 << 10
		matchesWalk := func(info os.FileInfo) bool {
			return info.Mode().IsRegular() && info.Size() == wf.size && info.ModTime().UnixNano() == wf.mtimeNano
		}
		if wf.size <= 0 || wf.size > maxFixtureStreamBytes || wf.mtimeNano <= 0 || !matchesWalk(fi) {
			return nil, fmt.Errorf("rebuild evidence stream outside admitted fixture size/version: %s", relPath)
		}
		body := make([]byte, wf.size)
		if _, err := io.ReadFull(io.NewSectionReader(f, 0, wf.size), body); err != nil {
			return nil, fmt.Errorf("read admitted fixture stream %s: %w", relPath, err)
		}
		after, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !matchesWalk(after) {
			return nil, fmt.Errorf("rebuild evidence stream changed while reading: %s", relPath)
		}
		return replay(relPath, wf, sha256.Sum256(body), func() (*parser.ExtractionResult, error) {
			return res, se.ExtractStream(relPath, bytes.NewReader(body), wf.size, emit)
		})
	}
	if idx.rebuildEvidenceByte != nil {
		return nil, fmt.Errorf("rebuild evidence requires a stream receipt: %s", relPath)
	}
	if eerr := se.ExtractStream(relPath, f, fi.Size(), emit); eerr != nil {
		return res, eerr
	}
	return res, nil
}
