package store_pebble

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

type inventoryFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type baseSeal struct {
	Format       int             `json:"format"`
	BaseRevision uint64          `json:"base_revision"`
	Attempt      attemptRecord   `json:"attempt"`
	Files        []inventoryFile `json:"files"`
	Nodes        uint64          `json:"nodes"`
	Edges        uint64          `json:"edges"`

	Namespaces []namespaceInventory `json:"namespaces,omitempty"`
}

func (c *catalog) Seal(ctx context.Context, handle *baseBuild) (*sealedBase, error) {
	if err := contextError(ctx, "seal", versionRef{}); err != nil {
		return nil, err
	}
	c.identity.writeMu.Lock()
	if handle != nil && handle.attempt != nil && handle.attempt.payload.catalog == c {
		if err := handle.attempt.payload.validateContractWitnesses(ctx, handle.attempt.record.Request.Inputs.ContractWitnesses); err != nil {
			c.identity.writeMu.Unlock()
			return nil, err
		}
	}
	c.identity.writeMu.Unlock()
	return c.sealCaptured(ctx, handle)
}

// sealCaptured follows a checked input capture. P rechecks those inputs.
func (c *catalog) sealCaptured(ctx context.Context, handle *baseBuild) (*sealedBase, error) {
	c.mu.Lock()
	if err := c.check("seal"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if handle == nil || handle.attempt == nil || c.builds[handle.Operation] != handle.attempt || handle.Store != handle.attempt.payload {
		c.mu.Unlock()
		return nil, fail(invalidInput, "seal", versionRef{}, storage.ErrCatalogInvalidValue)
	}
	b := handle.attempt
	b.payload.mu.Lock()
	if err := c.checkWriter(b); err != nil {
		b.payload.mu.Unlock()
		c.mu.Unlock()
		return nil, err
	}
	if err := b.payload.Err(); err != nil {
		err = errors.Join(err, c.recordBuildFailure(b))
		b.state.Store(failed)
		b.releaseBaseline()
		b.payload.mu.Unlock()
		c.mu.Unlock()
		return nil, fail(corruptPayload, "seal", b.record.Request.Inputs.Version, errors.Join(storage.ErrPayloadGenerationIncomplete, err))
	}
	b.state.Store(sealing) // no later write can pass the actual batch boundary
	snapshot := b.payload.db.NewSnapshot()
	b.payload.readers.Add(1)
	b.payload.mu.Unlock()
	c.mu.Unlock()
	candidate, err := func() (candidate *sealedBase, err error) {
		defer b.payload.readers.Done()
		defer func() { err = errors.Join(err, snapshot.Close()) }()
		return c.sealSnapshot(ctx, b, baseRows{snapshot})
	}()
	if err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		var stop *faultStop
		if !errors.As(err, &stop) {
			// Markers recheck the claim while Close cannot release OWNER.
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				err = errors.Join(err, c.recordBuildStop(b))
			} else {
				err = errors.Join(err, c.recordBuildFailure(b))
			}
		}
		b.state.Store(failed)
		b.releaseBaseline()
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err = c.checkClaim(b); err != nil {
		b.state.Store(failed)
		b.releaseBaseline()
		return nil, err
	}
	if err = c.checkGenerationLabel(b); err != nil {
		b.state.Store(failed)
		b.releaseBaseline()
		return nil, err
	}
	if err = b.payload.readContext(context.WithoutCancel(ctx), func(r baseRows) error {
		return b.payload.validateEffectiveProducers(r, b.record.Request.Inputs.RequiredProducers)
	}); err != nil {
		b.state.Store(failed)
		b.releaseBaseline()
		return nil, err
	}
	marker, err := json.Marshal(candidate.reference)
	if err != nil {
		return nil, err
	}
	if err = c.writeMetadata(context.WithoutCancel(ctx), []catalogPebbleChange{{Key: "a/sealed/" + digest([]byte(b.record.Request.Operation)), Value: marker}}); err != nil {
		err = errors.Join(err, c.recordBuildFailure(b))
		b.state.Store(failed)
		b.releaseBaseline()
		return nil, fail(ioFailure, "seal", b.record.Request.Inputs.Version, err)
	}
	c.validationMu.Lock()
	if c.validatedSeals == nil {
		c.validatedSeals = make(map[sealedReference]struct{})
	}
	c.validatedSeals[candidate.reference] = struct{}{}
	c.validationMu.Unlock()
	b.result = candidate
	b.state.Store(sealed)
	return candidate, nil
}

func (c *catalog) sealSnapshot(ctx context.Context, b *buildAttempt, source baseRows) (_ *sealedBase, err error) {
	version := b.record.Request.Inputs.Version
	if err := b.payload.validateEffectiveProducers(source, b.record.Request.Inputs.RequiredProducers); err != nil {
		return nil, fail(corruptPayload, "seal", version, err)
	}
	if err := validateSealedContractInputs(source, b.record.Request.Inputs.ContractInputs); err != nil {
		return nil, fail(corruptPayload, "seal", version, err)
	}
	dir, err := os.MkdirTemp(filepath.Join(c.root, "objects"), ".inventory-")
	if err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	defer func() {
		var stop *faultStop
		if err != nil && !errors.As(err, &stop) {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	destination, err := openBase(filepath.Join(dir, "graph"))
	if err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	// Private copy chunks need no independent durability; the complete closed
	// inventory is synced below before its seal can become eligible for P.
	destination.writeOptions = pebble.NoSync
	copyErr := rebuildDense(ctx, source, destination)
	if copyErr == nil {
		copyErr = b.payload.copyProducerWithdrawals(ctx, source, destination)
	}
	err = errors.Join(copyErr, destination.Close())
	if err != nil {
		return nil, fail(corruptPayload, "seal", version, err)
	}
	if err = c.point("payload_write"); err != nil {
		return nil, err
	}
	files, err := payloadInventory(dir)
	if err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	for _, file := range files {
		if err = contextError(ctx, "seal", version); err != nil {
			return nil, err
		}
		f, e := os.OpenFile(filepath.Join(dir, filepath.FromSlash(file.Path)), os.O_RDWR, 0)
		if e != nil {
			return nil, fail(ioFailure, "seal", version, e)
		}
		if e = errors.Join(f.Sync(), f.Close()); e != nil {
			return nil, fail(ioFailure, "seal", version, e)
		}
	}
	if err = syncDirectory(filepath.Join(dir, "graph")); err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	if err = c.point("payload_sync"); err != nil {
		return nil, err
	}
	// A fresh read-only map stream-validates the final payload, after sync and
	// before its seal. Rebuilding never inherits unused private slots/strings.
	nodes, edges, err := validateBase(ctx, filepath.Join(dir, "graph"))
	if err != nil {
		return nil, fail(corruptPayload, "seal", version, err)
	}
	namespaces, err := sealedSidecarInventory(ctx, source)
	if err != nil {
		return nil, fail(corruptPayload, "seal", version, err)
	}
	seal := baseSeal{Format: catalogFormat, BaseRevision: baseRevision, Attempt: b.record, Files: files, Nodes: nodes, Edges: edges, Namespaces: namespaces}
	raw, err := json.Marshal(seal)
	if err != nil {
		return nil, fail(invalidInput, "seal", version, err)
	}
	if err = c.writeObject(dir, "seal.json", raw, "seal_write", "seal_sync"); err != nil {
		return nil, err
	}
	if err = syncDirectory(dir); err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	if err = c.point("seal_dir_sync"); err != nil {
		return nil, err
	}
	sealDigest := digest(raw)
	final := filepath.Join(c.root, "objects", sealDigest)
	if err = os.Rename(dir, final); err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	if err = c.point("inventory_rename"); err != nil {
		return nil, err
	}
	if err = syncDirectory(filepath.Join(c.root, "objects")); err != nil {
		return nil, fail(ioFailure, "seal", version, err)
	}
	if err = c.point("inventory_parent_sync"); err != nil {
		return nil, err
	}
	return &sealedBase{reference: sealedReference{Generation: b.record.Generation, Version: version, Seal: sealDigest, InputDigest: b.record.InputDigest}, owner: c, attempt: b}, nil
}
func rebuildDense(ctx context.Context, source baseRows, destination *store) error {
	// Nodes get dense slots in logical-ID order. Edges retain E-slot order,
	// including the insertion-order tie breaker used by durable adjacency.
	const chunkSize = 128
	nodes := make([]*graph.Node, 0, chunkSize)
	flushNodes := func() error {
		err := destination.write(func(w *baseWrite) error {
			for _, n := range nodes {
				if err := w.putNode(n); err != nil {
					return err
				}
			}
			return nil
		})
		nodes = nodes[:0]
		return err
	}
	err := source.scan([]byte{'L'}, func(key, value []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		local, err := parseLocal(value)
		if err != nil {
			return false, err
		}
		if local&terminalBit != 0 {
			return true, nil
		}
		node, err := source.node(local)
		if err != nil {
			return false, err
		}
		if node == nil || string(key[1:]) != node.ID {
			return false, invalid("logical lookup disagrees with node")
		}
		nodes = append(nodes, node)
		if len(nodes) < chunkSize {
			return true, nil
		}
		err = flushNodes()
		return err == nil, err
	})
	if err != nil {
		return err
	}
	if len(nodes) != 0 {
		if err = flushNodes(); err != nil {
			return err
		}
	}
	rows := make([]reindexRow, 0, chunkSize)
	flushEdges := func() error {
		err := destination.write(func(w *baseWrite) error {
			for _, row := range rows {
				if err := w.addEdge(row.edge); err != nil {
					return err
				}
				eid, err := w.lookupEdge(row.edge)
				if err != nil {
					return err
				}
				for _, owner := range row.owners {
					text, err := source.text(owner)
					if err != nil {
						return err
					}
					id, err := w.intern(text)
					if err != nil {
						return err
					}
					if err = w.b.Set(numberKey('W', eid, id), localBytes(id), nil); err != nil {
						return err
					}
				}
			}
			return nil
		})
		rows = rows[:0]
		return err
	}
	err = source.scan([]byte{'E'}, func(key, _ []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		local, err := keyWord(key, 0)
		if err != nil {
			return false, err
		}
		edge, err := source.edge(local)
		if err != nil {
			return false, err
		}
		if edge.CrossRepo {
			return false, fail(unsupported, "seal", versionRef{}, errors.New("cross-version link outputs are not built"))
		}
		owners, err := source.owners(local)
		if err != nil {
			return false, err
		}
		rows = append(rows, reindexRow{edge: edge, owners: owners})
		if len(rows) < chunkSize {
			return true, nil
		}
		err = flushEdges()
		return err == nil, err
	})
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		if err = flushEdges(); err != nil {
			return err
		}
	}
	for _, key := range [][]byte{{'g', 'n'}, {'g', 'e'}} {
		before, err := source.local(key)
		if err != nil {
			return err
		}
		after, err := (baseRows{destination.db}).local(key)
		if err != nil {
			return err
		}
		if before != after {
			return invalid("private row counts disagree with the rebuilt base")
		}
	}
	beforeNamespaces, err := sealedSidecarInventory(ctx, source)
	if err != nil {
		return err
	}
	if err := copySidecars(ctx, source, destination); err != nil {
		return err
	}
	afterNamespaces, err := sealedSidecarInventory(ctx, baseRows{destination.db})
	if err != nil {
		return err
	}
	if !slices.Equal(beforeNamespaces, afterNamespaces) {
		return invalid("rebuilt payload namespace inventory disagrees")
	}
	revisions, err := source.get([]byte{'g', 'v'})
	if err != nil || revisions == nil {
		return err
	}
	return destination.write(func(w *baseWrite) error { return w.b.Set([]byte{'g', 'v'}, revisions, nil) })
}
func openSealedBase(path string) (*store, error) {
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true, ErrorIfNotExists: true})
	if err != nil {
		return nil, err
	}
	s := &store{baseCore: newBaseCore(db, path)}
	s.fullBase = true
	s.admit = func() error { return fail(staleOwner, "write", versionRef{}, storage.ErrPayloadGenerationSealed) }
	return s, nil
}
func validateBase(ctx context.Context, path string) (nodes, edges uint64, err error) {
	s, err := openSealedBase(path)
	if err != nil {
		return 0, 0, err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	return validateBaseRows(ctx, baseRows{s.db})
}

func validateBaseRows(ctx context.Context, r baseRows) (nodes, edges uint64, err error) {
	revision, err := r.local([]byte{'V'})
	if err != nil || revision != baseRevision {
		return 0, 0, errors.Join(err, invalid("unsupported base revision"))
	}
	err = r.scan([]byte{'N'}, func(key, raw []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		local, err := keyWord(key, 0)
		if err != nil {
			return false, err
		}
		node, err := decodeNode(raw, r.text)
		if err != nil {
			return false, err
		}
		mapped, err := r.local(logicalKey(node.ID))
		if err != nil {
			return false, err
		}
		nodes++
		if len(key) != 9 || local != nodes || mapped != local {
			return false, invalid("node slots are not dense and unique")
		}
		return true, nil
	})
	if err != nil {
		return 0, 0, err
	}
	err = r.scan([]byte{'E'}, func(key, _ []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		local, err := keyWord(key, 0)
		if err != nil {
			return false, err
		}
		edge, err := r.edge(local)
		if err != nil {
			return false, err
		}
		mapped, err := r.lookupEdge(edge)
		if err != nil {
			return false, err
		}
		edges++
		if len(key) != 9 || local != edges || mapped != local {
			return false, invalid("edge slots are not dense and unique")
		}
		file, err := r.dictID(edge.FilePath)
		if err != nil {
			return false, err
		}
		recorded, err := r.local(numberKey('f', file, local))
		if err != nil {
			return false, err
		}
		if recorded != local {
			return false, invalid("recorded-file edge index mismatch")
		}
		return true, nil
	})
	if err != nil {
		return 0, 0, err
	}
	if err := validateRecordedEdgeIndex(ctx, r, edges); err != nil {
		return 0, 0, err
	}
	n, err := r.local([]byte{'g', 'n'})
	if err != nil {
		return 0, 0, err
	}
	e, err := r.local([]byte{'g', 'e'})
	if err != nil || n != nodes || e != edges {
		return 0, 0, errors.Join(err, invalid("base counts disagree"))
	}
	return nodes, edges, nil
}
func payloadInventory(root string) ([]inventoryFile, error) {
	var files []inventoryFile
	err := filepath.WalkDir(filepath.Join(root, "graph"), func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("payload inventory contains a non-regular file")
		}
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		hash := sha256.New()
		size, err := io.Copy(hash, f)
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		files = append(files, inventoryFile{Path: filepath.ToSlash(relative), Size: size, SHA256: hex.EncodeToString(hash.Sum(nil))})
		return nil
	})
	slices.SortFunc(files, func(a, b inventoryFile) int { return strings.Compare(a.Path, b.Path) })
	return files, err
}
func (c *catalog) validateSeal(reference sealedReference) error {
	c.validationMu.Lock()
	defer c.validationMu.Unlock()
	if _, ok := c.validatedSeals[reference]; ok {
		return nil
	}
	if err := c.validateSealFiles(reference); err != nil {
		return err
	}
	if c.validatedSeals == nil {
		c.validatedSeals = make(map[sealedReference]struct{})
	}
	c.validatedSeals[reference] = struct{}{}
	return nil
}

func (c *catalog) validateSealFiles(reference sealedReference) error {
	if !validDigest(reference.Seal) {
		return fail(corruptPayload, "seal map", reference.Version, errors.New("invalid seal locator"))
	}
	sealPath, err := c.ownedPath(filepath.Join("objects", reference.Seal, "seal.json"))
	if err != nil {
		if missingOrShortRead(err) {
			err = &damagedObject{err}
		}
		return fail(corruptPayload, "seal map", reference.Version, err)
	}
	dir := filepath.Dir(sealPath)
	var seal baseSeal
	raw, err := readJSON(sealPath, &seal)
	if err != nil {
		var failure *lifecycleError
		if errors.As(err, &failure) && failure.Kind == resourceCap {
			return err
		}
		if damagedJSON(raw, reference.Seal, err) {
			err = &damagedObject{err}
		}
		return fail(corruptPayload, "seal map", reference.Version, err)
	}
	if digest(raw) != reference.Seal {
		return fail(corruptPayload, "seal map", reference.Version, &damagedObject{errors.New("seal digest mismatch")})
	}
	if seal.Format != catalogFormat || seal.BaseRevision != baseRevision {
		return fail(unsupported, "seal map", reference.Version, errors.New("unsupported seal/base format"))
	}
	_, inputDigest, err := captureBuildRequest(seal.Attempt.Request)
	if err != nil {
		return err
	}
	if reference.Generation <= 0 || seal.Attempt.Generation != reference.Generation || seal.Attempt.Format != catalogFormat || seal.Attempt.Incarnation == "" || seal.Attempt.OwnerToken == "" || seal.Attempt.InputDigest != inputDigest || inputDigest != reference.InputDigest || seal.Attempt.Request.Inputs.Version != reference.Version || len(seal.Files) == 0 {
		return fail(corruptPayload, "seal map", reference.Version, errors.New("seal identity mismatch"))
	}
	for index, file := range seal.Files {
		if !strings.HasPrefix(file.Path, "graph/") || path.Clean(file.Path) != file.Path || strings.Contains(file.Path, "\\") || file.Size < 0 || !validDigest(file.SHA256) || index > 0 && seal.Files[index-1].Path >= file.Path {
			return fail(corruptPayload, "seal map", reference.Version, errors.New("invalid sealed inventory"))
		}
	}
	files, err := payloadInventory(dir)
	if err != nil {
		if missingOrShortRead(err) {
			err = &damagedObject{err}
		}
		return fail(corruptPayload, "seal map", reference.Version, err)
	}
	if !slices.Equal(files, seal.Files) {
		return fail(corruptPayload, "seal map", reference.Version, &damagedObject{errors.New("payload digest/inventory mismatch")})
	}
	payload, err := openSealedBase(filepath.Join(dir, "graph"))
	if err != nil {
		return fail(corruptPayload, "seal map", reference.Version, err)
	}
	rows := baseRows{payload.db}
	nodes, edges, baseErr := validateBaseRows(context.Background(), rows)
	if baseErr == nil && (nodes != seal.Nodes || edges != seal.Edges) {
		baseErr = invalid("sealed graph counts disagree")
	}
	namespaces, scanErr := sealedSidecarInventory(context.Background(), rows)
	producerErr := errors.Join(validateSettledProducers(rows), validateRequiredProducers(rows, seal.Attempt.Request.Inputs.RequiredProducers), validateSealedContractInputs(rows, seal.Attempt.Request.Inputs.ContractInputs))
	closeErr := payload.Close()
	if err = errors.Join(baseErr, scanErr, producerErr, closeErr); err != nil {
		return fail(corruptPayload, "seal map", reference.Version, err)
	}
	if !slices.Equal(namespaces, seal.Namespaces) {
		return fail(corruptPayload, "seal map", reference.Version, errors.New("payload namespace inventory mismatch"))
	}
	return nil
}
func (c *catalog) writeObject(dir, name string, raw []byte, writePoint, syncPoint string) (err error) {
	if len(raw) > maxCatalogBytes {
		return fail(resourceCap, "write JSON", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fail(ioFailure, "write JSON", versionRef{}, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err = f.Write(raw); err != nil {
		return fail(ioFailure, "write JSON", versionRef{}, err)
	}
	if err = c.point(writePoint); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return fail(ioFailure, "sync JSON", versionRef{}, err)
	}
	if err = c.point(syncPoint); err != nil {
		return err
	}
	return nil
}
