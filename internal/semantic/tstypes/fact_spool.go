package tstypes

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// A page is deliberately capped by both files and encoded bytes. Facts from a
// single source file are indivisible, but source parsing already rejects files
// larger than maxFileBytes, so even that exception has a hard upstream bound.
// The byte cap charges only the paged class's payloads; the imports side-fetch
// that hydrates every non-imports page rides on top, so peak page bytes can
// modestly exceed it.
const (
	tstypesFactPageFiles = 32
	tstypesFactPageBytes = 4 << 20
)

type factPageStats struct {
	Class      factClass
	Files      int
	Facts      int
	Bytes      int
	CacheNodes int
	CacheEdges int
	CacheNames int
}

type stagedResolvedAlias struct {
	typeID  string
	alias   string
	traitID string
	method  string
}

type encodedCall struct {
	Line              int          `json:"line"`
	Method            string       `json:"method"`
	RecvType          string       `json:"recv_type,omitempty"`
	RecvPendingCallee string       `json:"recv_pending_callee,omitempty"`
	RecvCallTypeArg   string       `json:"recv_call_type_arg,omitempty"`
	RecvIdent         string       `json:"recv_ident,omitempty"`
	RecvChain         *encodedCall `json:"recv_chain,omitempty"`
	Inferred          bool         `json:"inferred,omitempty"`
	ArgCount          int          `json:"arg_count,omitempty"`
	ArgKnown          bool         `json:"arg_known,omitempty"`
	Owner             string       `json:"owner,omitempty"`
}

type encodedSuper struct {
	TypeName  string         `json:"type_name"`
	SuperName string         `json:"super_name"`
	Kind      graph.EdgeKind `json:"kind,omitempty"`
	Line      int            `json:"line,omitempty"`
}

type encodedMeta struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Owner string `json:"owner,omitempty"`
	Name  string `json:"name,omitempty"`
	Line  int    `json:"line,omitempty"`
}

type encodedAlias struct {
	TypeName string `json:"type_name"`
	Alias    string `json:"alias"`
	Trait    string `json:"trait,omitempty"`
	Method   string `json:"method"`
	Line     int    `json:"line,omitempty"`
}

func encodeCallFact(in *callFact) *encodedCall {
	if in == nil {
		return nil
	}
	return &encodedCall{
		Line: in.line, Method: in.method, RecvType: in.recvType,
		RecvPendingCallee: in.recvPendingCallee, RecvCallTypeArg: in.recvCallTypeArg,
		RecvIdent: in.recvIdent, RecvChain: encodeCallFact(in.recvChain),
		Inferred: in.inferred, ArgCount: in.argCount, ArgKnown: in.argKnown,
		Owner: in.owner,
	}
}

func decodeCallFact(in *encodedCall) *callFact {
	if in == nil {
		return nil
	}
	return &callFact{
		line: in.Line, method: in.Method, recvType: in.RecvType,
		recvPendingCallee: in.RecvPendingCallee, recvCallTypeArg: in.RecvCallTypeArg,
		recvIdent: in.RecvIdent, recvChain: decodeCallFact(in.RecvChain),
		inferred: in.Inferred, argCount: in.ArgCount, argKnown: in.ArgKnown,
		owner: in.Owner,
	}
}

// factClass partitions one file's facts by the phase that applies them.
// Values are stable spool row keys — the temp spool never outlives a pass,
// so renumbering is safe across builds but pointless.
type factClass int

const (
	classImports factClass = iota
	classSupers
	classMetas
	classAliases
	classCalls

	factClassCount = iota // 5 — auto-tracks any class added above
)

// marshalClassPayloads encodes one file's facts as per-class JSON arrays,
// omitting empty classes entirely — a file with no aliases contributes no
// aliases row, which is what lets a phase skip files wholesale.
func marshalClassPayloads(facts *fileFacts) (map[factClass][]byte, error) {
	out := make(map[factClass][]byte, 5)
	put := func(class factClass, v any, n int) error {
		if n == 0 {
			return nil
		}
		blob, err := json.Marshal(v)
		if err != nil {
			return err
		}
		out[class] = blob
		return nil
	}
	if err := put(classImports, facts.imports, len(facts.imports)); err != nil {
		return nil, err
	}
	wireSupers := make([]encodedSuper, 0, len(facts.supers))
	for _, fact := range facts.supers {
		wireSupers = append(wireSupers, encodedSuper{fact.typeName, fact.superName, fact.kind, fact.line})
	}
	if err := put(classSupers, wireSupers, len(wireSupers)); err != nil {
		return nil, err
	}
	wireMetas := make([]encodedMeta, 0, len(facts.metas))
	for _, fact := range facts.metas {
		wireMetas = append(wireMetas, encodedMeta{fact.key, fact.value, fact.owner, fact.name, fact.line})
	}
	if err := put(classMetas, wireMetas, len(wireMetas)); err != nil {
		return nil, err
	}
	wireAliases := make([]encodedAlias, 0, len(facts.aliases))
	for _, fact := range facts.aliases {
		wireAliases = append(wireAliases, encodedAlias{fact.typeName, fact.alias, fact.trait, fact.method, fact.line})
	}
	if err := put(classAliases, wireAliases, len(wireAliases)); err != nil {
		return nil, err
	}
	wireCalls := make([]encodedCall, 0, len(facts.calls))
	for i := range facts.calls {
		wireCalls = append(wireCalls, *encodeCallFact(&facts.calls[i]))
	}
	if err := put(classCalls, wireCalls, len(wireCalls)); err != nil {
		return nil, err
	}
	return out, nil
}

// unmarshalClassPayload appends one class's decoded facts onto facts.
func unmarshalClassPayload(facts *fileFacts, class factClass, payload []byte) error {
	switch class {
	case classImports:
		return json.Unmarshal(payload, &facts.imports)
	case classSupers:
		var wire []encodedSuper
		if err := json.Unmarshal(payload, &wire); err != nil {
			return err
		}
		for _, fact := range wire {
			facts.supers = append(facts.supers, superFact{fact.TypeName, fact.SuperName, fact.Kind, fact.Line})
		}
	case classMetas:
		var wire []encodedMeta
		if err := json.Unmarshal(payload, &wire); err != nil {
			return err
		}
		for _, fact := range wire {
			facts.metas = append(facts.metas, metaFact{fact.Key, fact.Value, fact.Owner, fact.Name, fact.Line})
		}
	case classAliases:
		var wire []encodedAlias
		if err := json.Unmarshal(payload, &wire); err != nil {
			return err
		}
		for _, fact := range wire {
			facts.aliases = append(facts.aliases, aliasFact{fact.TypeName, fact.Alias, fact.Trait, fact.Method, fact.Line})
		}
	case classCalls:
		var wire []encodedCall
		if err := json.Unmarshal(payload, &wire); err != nil {
			return err
		}
		for i := range wire {
			facts.calls = append(facts.calls, *decodeCallFact(&wire[i]))
		}
	default:
		return fmt.Errorf("unknown fact class %d", class)
	}
	return nil
}

type stagedFileFacts struct {
	facts    *fileFacts
	payloads map[factClass][]byte
	bytes    int
}

func stageFileFacts(facts *fileFacts) (stagedFileFacts, error) {
	payloads, err := marshalClassPayloads(facts)
	if err != nil {
		return stagedFileFacts{}, err
	}
	total := 0
	for _, payload := range payloads {
		total += len(payload)
	}
	return stagedFileFacts{facts: facts, payloads: payloads, bytes: total}, nil
}

// appendFiles publishes a writer page as one sorted run. Absent classes do
// not erase previously staged payloads; later records replace present keys.
func (s *factSpool) appendFiles(records []stagedFileFacts) error {
	var rows []factRunRecord
	for _, record := range records {
		if record.facts == nil {
			continue
		}
		rows = append(rows, factRunRecord{"f" + record.facts.file, record.facts.repoPrefix, nil})
		for class, payload := range record.payloads {
			rows = append(rows, factRunRecord{string(byte(class)) + record.facts.file, record.facts.repoPrefix, payload})
		}
	}
	return s.appendRun(rows, s.sequence)
}

// pageClass keeps the existing file and class-byte caps. Imports are hydrated
// only for this page; the indivisible-file exception remains unchanged.
func (s *factSpool) pageClass(ctx context.Context, class factClass, after string) ([]*fileFacts, string, factPageStats, error) {
	page := make([]*fileFacts, 0, tstypesFactPageFiles)
	last := after
	stats := factPageStats{Class: class}
	prefix := string(byte(class))
	runs, err := s.readers(ctx)
	if err != nil {
		return nil, last, stats, err
	}
	defer runs.close()
	err = runs.walk(ctx, prefix+after, string(byte(class+1)), func(row *factRun) (bool, error) {
		if row.key <= prefix+after {
			return false, nil
		}
		size := int(row.end - row.payload)
		if len(page) > 0 && stats.Bytes+size > tstypesFactPageBytes {
			return true, nil
		}
		payload, err := row.bytes()
		if err != nil {
			return false, err
		}
		facts := &fileFacts{file: row.key[1:], repoPrefix: row.repo}
		if err = unmarshalClassPayload(facts, class, payload); err != nil {
			return false, fmt.Errorf("decode facts for %s: %w", facts.file, err)
		}
		page = append(page, facts)
		last = facts.file
		stats.Files++
		stats.Bytes += size
		return len(page) == tstypesFactPageFiles, nil
	})
	if err != nil {
		return nil, last, stats, err
	}
	if class != classImports {
		ranges := make([]factRunRange, len(page))
		for i, facts := range page {
			key := string(byte(classImports)) + facts.file
			ranges[i] = factRunRange{key, key + "\x00"}
		}
		if err = runs.join(ctx, ranges, func(i int, row *factRun) (bool, error) {
			payload, readErr := row.bytes()
			if readErr != nil {
				return false, readErr
			}
			if err := unmarshalClassPayload(page[i], classImports, payload); err != nil {
				return false, fmt.Errorf("decode imports for %s: %w", page[i].file, err)
			}
			return false, nil
		}); err != nil {
			return nil, last, stats, err
		}
	}
	for _, facts := range page {
		stats.Facts += len(facts.imports) + len(facts.calls) + len(facts.supers) + len(facts.metas) + len(facts.aliases)
	}
	return page, last, stats, nil
}
func (s *factSpool) pageFiles(ctx context.Context, after string) ([]*fileFacts, string, error) {
	page := make([]*fileFacts, 0, tstypesFactPageFiles)
	last := after
	err := s.walk(ctx, "f"+after, "g", func(row *factRun) (bool, error) {
		if row.key <= "f"+after {
			return false, nil
		}
		page = append(page, &fileFacts{file: row.key[1:], repoPrefix: row.repo})
		last = row.key[1:]
		return len(page) == tstypesFactPageFiles, nil
	})
	return page, last, err
}

// Zero escaping keeps arbitrary type IDs distinct and byte-sortable before the
// big-endian insertion sequence. Same-type alias insertion order is preserved.
func factAliasPrefix(id string) string {
	return "a" + strings.ReplaceAll(id, "\x00", "\x00\xff") + "\x00\x00"
}
func (s *factSpool) appendAliases(records []stagedResolvedAlias) error {
	if uint64(len(records)) > math.MaxUint64-s.sequence {
		return fmt.Errorf("fact alias sequence exhausted")
	}
	sequence := s.sequence
	rows := make([]factRunRecord, 0, len(records))
	for _, record := range records {
		sequence++
		var suffix [8]byte
		binary.BigEndian.PutUint64(suffix[:], sequence)
		payload, err := json.Marshal([3]string{record.alias, record.traitID, record.method})
		if err != nil {
			return err
		}
		rows = append(rows, factRunRecord{factAliasPrefix(record.typeID) + string(suffix[:]), "", payload})
	}
	return s.appendRun(rows, sequence)
}

func (s *factSpool) aliasesForTypeIDs(ctx context.Context, ids []string) ([]stagedResolvedAlias, error) {
	ids = uniqueSortedIDs(ids)
	if len(ids) == 0 {
		return nil, nil
	}
	runs, err := s.readers(ctx)
	if err != nil {
		return nil, err
	}
	defer runs.close()
	ranges := make([]factRunRange, len(ids))
	for i, id := range ids {
		prefix := factAliasPrefix(id)
		ranges[i] = factRunRange{prefix, prefix[:len(prefix)-1] + "\x01"}
	}
	var out []stagedResolvedAlias
	if err := runs.join(ctx, ranges, func(i int, row *factRun) (bool, error) {
		payload, err := row.bytes()
		if err != nil {
			return false, err
		}
		var fields [3]string
		if err = json.Unmarshal(payload, &fields); err != nil {
			return false, err
		}
		out = append(out, stagedResolvedAlias{ids[i], fields[0], fields[1], fields[2]})
		return false, nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}
