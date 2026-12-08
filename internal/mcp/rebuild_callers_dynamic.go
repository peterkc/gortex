package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer/source"
)

func (r rebuildCallerRows) callerBoundaries(ctx context.Context, seed *graph.Node) ([]graph.EpistemicBoundary, []graph.DynamicBoundary, error) {
	p := rebuildCallerBoundaryRows{seed: seed, snapshot: r.read.snapshot}
	boundaries, _ := graph.CallerBoundariesContext(ctx, &p, []string{seed.ID}, 0)
	if err := errors.Join(ctx.Err(), p.err); err != nil {
		return nil, nil, err
	}
	if len(boundaries) == 0 || seed.StartLine <= 0 {
		return boundaries, nil, nil
	}

	raw, err := r.readBoundarySource(ctx, seed)
	if err != nil {
		return nil, nil, err
	}
	var lookupErr error
	dynamic := scanDynamicBoundaryBody(seed, raw, func(_, key string) []string {
		if lookupErr != nil || !isIdentifierKey(key) {
			return nil
		}
		var candidates []string
		lookupErr = r.read.snapshot.VisitExactNameContext(ctx, key, func(n *graph.Node) error {
			if len(candidates) < maxDynamicBoundaryCandidates && r.owns(n) && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
				candidates = append(candidates, n.ID)
			}
			return nil
		})
		return candidates
	})
	if err := errors.Join(ctx.Err(), lookupErr); err != nil {
		return nil, nil, err
	}
	return boundaries, dynamic, nil
}

func (r rebuildCallerRows) readBoundarySource(ctx context.Context, seed *graph.Node) ([]byte, error) {
	rootPath := r.read.checkout.CheckoutRoot
	if !filepath.IsAbs(rootPath) {
		return nil, rebuildBoundarySourceRefusal("source unreadable")
	}
	// The graph path carries its owner prefix; the manifest key is the
	// literal checkout-relative path. Do not clean it into another key.
	rel := seed.FilePath
	if prefix := r.read.checkout.RepoPrefix; prefix != "" {
		suffix, ok := strings.CutPrefix(rel, prefix+"/")
		if !ok {
			return nil, rebuildBoundarySourceRefusal("path escapes root")
		}
		rel = suffix
	}
	if rel == "." || path.Clean(rel) != rel || !filepath.IsLocal(filepath.FromSlash(rel)) || strings.ContainsAny(rel, "\\\x00") {
		return nil, rebuildBoundarySourceRefusal("path escapes root")
	}
	manifest, err := r.read.snapshot.ManifestFile(rel)
	if err != nil || manifest.Path == "" {
		return nil, rebuildBoundarySourceRefusal("source unreadable")
	}
	if manifest.Kind == 'l' {
		return nil, rebuildBoundarySourceRefusal("path escapes root")
	}
	if manifest.Kind != 'f' {
		return nil, rebuildBoundarySourceRefusal("source unreadable")
	}

	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, rebuildBoundarySourceRefusal("source unreadable")
	}
	defer root.Close()
	observed, err := source.ObserveFrozenLiteralRootPath(ctx, root, rel)
	if err != nil {
		return nil, rebuildBoundarySourceReadError(ctx, err)
	}
	raw, err := observed.Read(ctx, manifest.Size)
	if err != nil {
		return nil, rebuildBoundarySourceReadError(ctx, err)
	}
	// Content in the manifest is BLAKE3 of the whole file, not of the
	// symbol body. Only scan the buffer we just verified.
	if int64(len(raw)) != manifest.Size || blake3.Sum256(raw) != manifest.Content {
		return nil, rebuildBoundarySourceRefusal("source changed since pin")
	}
	return raw, nil
}

func rebuildBoundarySourceReadError(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, source.ErrOutsideRoot),
		// The literal-path helper exposes this as detail on ErrFrozenRootPath;
		// its before/after recheck can wrap that detail on ErrFrozenRootChanged.
		strings.HasSuffix(err.Error(), ": literal path crosses a symlink: "+source.ErrFrozenRootPath.Error()):
		return rebuildBoundarySourceRefusal("path escapes root")
	case errors.Is(err, source.ErrRegularFileTooLarge):
		return rebuildBoundarySourceRefusal("source changed since pin")
	default:
		return rebuildBoundarySourceRefusal("source unreadable")
	}
}

func rebuildBoundarySourceRefusal(reason string) error {
	return fmt.Errorf("dynamic_boundaries: %s: %w", reason, errors.ErrUnsupported)
}
