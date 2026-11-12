package mcp

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
)

// Small walks stay in memory. A large walk spills compact values into
// a private temporary artifact, not the application store. Calls open and
// close it independently; no file handle is cached across calls.
type symbolPageStorage struct {
	memory *symbolPageMemory
	path   string
}
type symbolPageMemory struct {
	discovered map[string]bool
	pending    []symbolPageCandidate
	pages      map[int]symbolPageReplay
	bytes      int
}
type symbolPageTransaction struct {
	storage        *symbolPageStorage
	draft          *symbolPageMemory
	disk           *symbolPageDisk
	readers        symbolRunReaders
	added          []symbolPageCandidate
	ordinals       map[string]int
	total, pending int
}

func newSymbolPageStorage() *symbolPageStorage {
	return &symbolPageStorage{memory: &symbolPageMemory{discovered: map[string]bool{}, pages: map[int]symbolPageReplay{}}}
}
func (storage *symbolPageStorage) close() {
	if storage.path != "" {
		_ = os.RemoveAll(filepath.Dir(storage.path))
		storage.path = ""
	}
}
func openSymbolPageArtifact(ctx context.Context, path string) (*symbolPageDisk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return openSymbolPageDisk(path)
}
func candidateBytes(candidate symbolPageCandidate) int {
	return len(candidate.id) + len(candidate.node) + len(candidate.row) + len(candidate.rank) + 128
}
func (storage *symbolPageStorage) spill(ctx context.Context) error {
	if storage.path != "" {
		return nil
	}
	dir, err := os.MkdirTemp("", "gortex-symbol-pages-")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "sequence")
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(dir)
		}
	}()
	if err = os.Mkdir(path, 0o700); err != nil {
		return err
	}
	disk, err := openSymbolPageArtifact(ctx, path)
	if err != nil {
		return err
	}
	pending := make(map[string]bool, len(storage.memory.pending))
	for _, candidate := range storage.memory.pending {
		pending[candidate.id] = true
	}
	var retired []string
	for id := range storage.memory.discovered {
		if !pending[id] {
			retired = append(retired, id)
		}
	}
	sort.Strings(retired)
	var rows []symbolRunRecord
	ordinal := 0
	for _, id := range retired {
		rows = append(rows, symbolRunRecord{"d" + id, symbolOrdinalBytes(ordinal)})
		ordinal++
	}
	for _, candidate := range storage.memory.pending {
		payload, encodeErr := marshalSymbolCandidate(candidate)
		if encodeErr != nil {
			return encodeErr
		}
		rows = append(rows, symbolRunRecord{"d" + candidate.id, symbolOrdinalBytes(ordinal)}, symbolRunRecord{"q" + string(symbolOrdinalBytes(ordinal)), payload})
		ordinal++
	}
	for position, replay := range storage.memory.pages {
		payload, encodeErr := marshalSymbolReplay(replay)
		if encodeErr != nil {
			return encodeErr
		}
		rows = append(rows, symbolRunRecord{"p" + string(symbolOrdinalBytes(position)), payload})
	}
	// Even an empty spill has a selected native state.
	if len(rows) == 0 {
		rows = append(rows, symbolRunRecord{"empty", nil})
	}
	if err = disk.appendRun(ctx, rows, ordinal, len(storage.memory.pending), len(retired)); err != nil {
		return err
	}
	storage.path = path
	storage.memory = nil
	success = true
	return nil
}
func (storage *symbolPageStorage) replay(ctx context.Context, position int) (symbolPageReplay, bool, error) {
	if storage.path == "" {
		replay, ok := storage.memory.pages[position]
		return replay, ok, nil
	}
	disk, err := openSymbolPageArtifact(ctx, storage.path)
	if err != nil {
		return symbolPageReplay{}, false, err
	}
	readers, err := disk.readers(ctx)
	if err != nil {
		return symbolPageReplay{}, false, err
	}
	defer readers.close()
	payload, ok, err := symbolPoint(ctx, readers, "p"+string(symbolOrdinalBytes(position)))
	if err != nil || !ok {
		return symbolPageReplay{}, ok, err
	}
	var replay symbolReplayWire
	if err = json.Unmarshal(payload, &replay); err != nil {
		return symbolPageReplay{}, false, err
	}
	return symbolPageReplay{result: replay.Result, nodes: replay.Nodes}, true, nil
}
func (storage *symbolPageStorage) begin(ctx context.Context, candidates []symbolPageCandidate) (*symbolPageTransaction, error) {
	if storage.path == "" {
		added := 0
		for _, candidate := range candidates {
			if !storage.memory.discovered[candidate.id] {
				added += candidateBytes(candidate)
			}
		}
		if storage.memory.bytes+added > symbolPageSequenceBytes {
			if err := storage.spill(ctx); err != nil {
				return nil, err
			}
		}
	}
	stage := &symbolPageTransaction{storage: storage}
	if storage.path == "" {
		memory := storage.memory
		stage.draft = &symbolPageMemory{discovered: make(map[string]bool, len(memory.discovered)+len(candidates)), pending: append([]symbolPageCandidate(nil), memory.pending...), pages: memory.pages, bytes: memory.bytes}
		for id := range memory.discovered {
			stage.draft.discovered[id] = true
		}
		for _, candidate := range candidates {
			if stage.draft.discovered[candidate.id] {
				continue
			}
			stage.draft.discovered[candidate.id] = true
			stage.draft.pending = append(stage.draft.pending, candidate)
			stage.draft.bytes += candidateBytes(candidate)
		}
		stage.total = len(stage.draft.discovered)
		stage.pending = len(stage.draft.pending)
		return stage, nil
	}
	disk, err := openSymbolPageArtifact(ctx, storage.path)
	if err != nil {
		return nil, err
	}
	stage.disk = disk
	stage.readers, err = disk.readers(ctx)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			stage.rollback()
		}
	}()
	stage.total, stage.pending = disk.total, disk.pending
	stage.ordinals = map[string]int{}
	keys := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		keys = append(keys, "d"+candidate.id)
	}
	discovered, err := symbolPoints(ctx, stage.readers, keys)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		if _, added := stage.ordinals[candidate.id]; added {
			continue
		}
		if _, found := discovered["d"+candidate.id]; found {
			continue
		}
		stage.ordinals[candidate.id] = stage.total
		stage.added = append(stage.added, candidate)
		stage.total++
		stage.pending++
	}
	success = true
	return stage, nil
}
func (stage *symbolPageTransaction) page(ctx context.Context, limit int) ([]symbolPageCandidate, error) {
	if limit == 0 {
		return nil, nil
	}
	if stage.disk == nil {
		return stage.draft.pending[:min(limit, len(stage.draft.pending))], nil
	}
	var page []symbolPageCandidate
	err := stage.readers.walk(ctx, "q"+string(symbolOrdinalBytes(stage.disk.head)), "r", func(row *symbolRun) (bool, error) {
		if row.end == row.payload {
			return false, nil
		}
		payload, err := row.bytes()
		if err != nil {
			return false, err
		}
		candidate, err := unmarshalSymbolCandidate(payload)
		if err != nil {
			return false, err
		}
		page = append(page, candidate)
		return len(page) >= limit, nil
	})
	if err != nil {
		return nil, err
	}
	for _, candidate := range stage.added {
		if len(page) >= limit {
			break
		}
		page = append(page, candidate)
	}
	return page, nil
}
func (stage *symbolPageTransaction) commit(ctx context.Context, position int, replay symbolPageReplay, returned []symbolPageCandidate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := json.Marshal(replay.result)
	if err != nil {
		return err
	}
	nodes, err := json.Marshal(replay.nodes)
	if err != nil {
		return err
	}
	if stage.disk == nil && stage.draft.bytes+len(result)+len(nodes) > symbolPageSequenceBytes {
		// Spill only committed history, then stage this call again. Prior cursor
		// replay remains usable if the filesystem or cancellation rejects the spill.
		if err = stage.storage.spill(ctx); err != nil {
			return err
		}
		next, err := stage.storage.begin(ctx, stage.draft.pending)
		if err != nil {
			return err
		}
		defer next.rollback()
		return next.commit(ctx, position, replay, returned)
	}
	if stage.disk == nil {
		seen := make(map[string]bool, len(returned))
		for _, candidate := range returned {
			seen[candidate.id] = true
		}
		kept := make([]symbolPageCandidate, 0, len(stage.draft.pending)-len(returned))
		for _, candidate := range stage.draft.pending {
			if !seen[candidate.id] {
				kept = append(kept, candidate)
			}
		}
		pages := make(map[int]symbolPageReplay, len(stage.draft.pages)+1)
		for index, value := range stage.draft.pages {
			pages[index] = value
		}
		pages[position] = replay
		stage.draft.pending = kept
		stage.draft.pages = pages
		stage.draft.bytes += len(result) + len(nodes)
		stage.storage.memory = stage.draft
		return nil
	}
	rows := make([]symbolRunRecord, 0, len(stage.added)*2+len(returned)+1)
	for _, candidate := range stage.added {
		ordinal := stage.ordinals[candidate.id]
		payload, encodeErr := marshalSymbolCandidate(candidate)
		if encodeErr != nil {
			return encodeErr
		}
		rows = append(rows, symbolRunRecord{"d" + candidate.id, symbolOrdinalBytes(ordinal)}, symbolRunRecord{"q" + string(symbolOrdinalBytes(ordinal)), payload})
	}
	keys := make([]string, 0, len(returned))
	for _, candidate := range returned {
		if _, added := stage.ordinals[candidate.id]; !added {
			keys = append(keys, "d"+candidate.id)
		}
	}
	discovered, err := symbolPoints(ctx, stage.readers, keys)
	if err != nil {
		return err
	}
	emitted := map[int]bool{}
	for _, candidate := range returned {
		ordinal, found := stage.ordinals[candidate.id]
		if !found {
			payload, ok := discovered["d"+candidate.id]
			if !ok {
				continue
			}
			if len(payload) != 8 {
				return fmt.Errorf("invalid symbol ordinal")
			}
			ordinal = int(binary.BigEndian.Uint64(payload))
		}
		emitted[ordinal] = true
		rows = append(rows, symbolRunRecord{"q" + string(symbolOrdinalBytes(ordinal)), nil})
	}
	payload, err := marshalSymbolReplay(replay)
	if err != nil {
		return err
	}
	rows = append(rows, symbolRunRecord{"p" + string(symbolOrdinalBytes(position)), payload})
	head := stage.total
	err = stage.readers.walk(ctx, "q"+string(symbolOrdinalBytes(stage.disk.head)), "r", func(row *symbolRun) (bool, error) {
		if len(row.key) != 9 {
			return false, fmt.Errorf("invalid symbol queue key")
		}
		ordinal := int(binary.BigEndian.Uint64([]byte(row.key[1:])))
		if row.end > row.payload && !emitted[ordinal] {
			head = ordinal
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	if head == stage.total {
		for _, candidate := range stage.added {
			ordinal := stage.ordinals[candidate.id]
			if !emitted[ordinal] {
				head = ordinal
				break
			}
		}
	}
	stage.readers.close()
	stage.readers = nil
	return stage.disk.appendRun(ctx, rows, stage.total, stage.pending-len(emitted), head)
}
func (stage *symbolPageTransaction) rollback() { stage.readers.close(); stage.readers = nil }

type symbolCandidateWire struct {
	ID   string `json:"id"`
	Node []byte `json:"node"`
	Row  []byte `json:"row"`
	Rank []byte `json:"rank"`
}
type symbolReplayWire struct {
	Result *mcplib.CallToolResult `json:"result"`
	Nodes  []*graph.Node          `json:"nodes"`
}

func symbolOrdinalBytes(ordinal int) []byte {
	var value [8]byte
	binary.BigEndian.PutUint64(value[:], uint64(ordinal))
	return value[:]
}
func marshalSymbolCandidate(candidate symbolPageCandidate) ([]byte, error) {
	return json.Marshal(symbolCandidateWire{candidate.id, candidate.node, candidate.row, candidate.rank})
}
func unmarshalSymbolCandidate(payload []byte) (symbolPageCandidate, error) {
	var wire symbolCandidateWire
	err := json.Unmarshal(payload, &wire)
	return symbolPageCandidate{wire.ID, wire.Node, wire.Row, wire.Rank}, err
}
func marshalSymbolReplay(replay symbolPageReplay) ([]byte, error) {
	return json.Marshal(symbolReplayWire{replay.result, replay.nodes})
}
func symbolPoint(ctx context.Context, readers symbolRunReaders, key string) ([]byte, bool, error) {
	var payload []byte
	found := false
	err := readers.walk(ctx, key, key+"\x00", func(row *symbolRun) (bool, error) {
		var err error
		payload, err = row.bytes()
		found = true
		return true, err
	})
	return payload, found, err
}

// symbolPoints keeps lookup order separate from discovery order. The latter
// determines queue ordinals and must remain the caller's first-seen order.
func symbolPoints(ctx context.Context, readers symbolRunReaders, keys []string) (map[string][]byte, error) {
	keys = append([]string(nil), keys...)
	sort.Strings(keys)
	ranges := make([]symbolRunRange, 0, len(keys))
	for i, key := range keys {
		if i == 0 || key != keys[i-1] {
			ranges = append(ranges, symbolRunRange{key, key + "\x00"})
		}
	}
	out := make(map[string][]byte, len(ranges))
	err := readers.join(ctx, ranges, func(_ int, row *symbolRun) (bool, error) {
		payload, err := row.bytes()
		if err != nil {
			return false, err
		}
		out[row.key] = payload
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
