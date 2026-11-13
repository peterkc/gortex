package persistence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
)

// AccountingDrop is one logical accounting write. Keep this value when retrying
// publication: its UUIDv7 identity, timestamps, checksum and bytes never change.
// Publication deliberately does not sync a file or directory. Rename survives
// process kill, but power loss may lose the newest queued events (WAL/NORMAL).
// A queued write is not an imported write.
type AccountingDrop struct {
	content  dropContent
	checksum string
	encoded  []byte
}

type dropContent struct {
	Version int            `json:"version"`
	WriteID string         `json:"write_id"`
	Savings []SavingsEvent `json:"savings"`
	CLI     []CLIEvent     `json:"cli"`
}

type dropEnvelope struct {
	Content  dropContent `json:"content"`
	Checksum string      `json:"checksum"`
}

var ErrAccountingDropConflict = errors.New("persistence: conflicting accounting drop ID")

// NewAccountingDrop snapshots a batch and stamps zero times once, at the
// producer. Equal content gets distinct IDs; content is not an operation key.
func NewAccountingDrop(batch AccountingBatch) (AccountingDrop, error) {
	if len(batch.Savings)+len(batch.CLI) == 0 || len(batch.Drops) != 0 {
		return AccountingDrop{}, errors.New("persistence: accounting drop requires events, not nested drops")
	}
	id, err := uuid.NewV7()
	if err != nil {
		return AccountingDrop{}, fmt.Errorf("persistence: accounting drop ID: %w", err)
	}
	content := dropContent{Version: 1, WriteID: id.String(), Savings: slices.Clone(batch.Savings), CLI: slices.Clone(batch.CLI)}
	now := time.Now().UTC()
	for i := range content.Savings {
		if content.Savings[i].TS.IsZero() {
			content.Savings[i].TS = now
		}
		content.Savings[i].TS = content.Savings[i].TS.UTC()
	}
	for i := range content.CLI {
		if content.CLI[i].TS.IsZero() {
			content.CLI[i].TS = now
		}
		content.CLI[i].TS = content.CLI[i].TS.UTC()
	}
	return encodeAccountingDrop(content)
}

func encodeAccountingDrop(content dropContent) (AccountingDrop, error) {
	payload, err := json.Marshal(content)
	if err != nil {
		return AccountingDrop{}, fmt.Errorf("persistence: encode accounting drop: %w", err)
	}
	sum := sha256.Sum256(payload)
	checksum := hex.EncodeToString(sum[:])
	encoded, err := json.Marshal(dropEnvelope{Content: content, Checksum: checksum})
	if err != nil {
		return AccountingDrop{}, fmt.Errorf("persistence: encode accounting envelope: %w", err)
	}
	if len(encoded) > maxAuthoredFileBytes {
		return AccountingDrop{}, errors.New("persistence: accounting drop exceeds authored file limit")
	}
	return AccountingDrop{content: content, checksum: checksum, encoded: encoded}, nil
}

func parseAccountingDrop(data []byte) (AccountingDrop, error) {
	if len(data) > maxAuthoredFileBytes {
		return AccountingDrop{}, errors.New("persistence: accounting drop exceeds authored file limit")
	}
	var envelope dropEnvelope
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return AccountingDrop{}, fmt.Errorf("persistence: decode accounting drop: %w", err)
	}
	content := envelope.Content
	id, err := uuid.Parse(content.WriteID)
	if err != nil || id.Version() != 7 || id.Variant() != uuid.RFC4122 || id.String() != content.WriteID {
		return AccountingDrop{}, errors.New("persistence: accounting drop requires a canonical UUIDv7 write ID")
	}
	if content.Version != 1 || len(content.Savings)+len(content.CLI) == 0 {
		return AccountingDrop{}, errors.New("persistence: unsupported or empty accounting drop")
	}
	for _, event := range content.Savings {
		if event.TS.IsZero() {
			return AccountingDrop{}, errors.New("persistence: accounting drop has no producer timestamp")
		}
	}
	for _, event := range content.CLI {
		if event.TS.IsZero() {
			return AccountingDrop{}, errors.New("persistence: accounting drop has no producer timestamp")
		}
	}
	drop, err := encodeAccountingDrop(content)
	if err != nil {
		return AccountingDrop{}, err
	}
	if drop.checksum != envelope.Checksum {
		return AccountingDrop{}, errors.New("persistence: accounting drop checksum mismatch")
	}
	// Version 1 is the exact writer encoding, not arbitrary human-authored JSON.
	// This also rejects duplicate/aliased/missing fields and trailing values.
	if !bytes.Equal(drop.encoded, data) {
		return AccountingDrop{}, errors.New("persistence: non-canonical accounting drop schema")
	}
	return drop, nil
}

func (d AccountingDrop) WriteID() string { return d.content.WriteID }

// Publish writes/closes a unique tmp file, then renames it into new/. It never
// opens a database or socket. Failure is not successful publication.
func (d AccountingDrop) Publish(dataDir string) error {
	return d.publish(dataDir, func(root *os.Root, name string) (io.WriteCloser, error) {
		return root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	}, (*os.Root).Rename)
}

func (d AccountingDrop) publish(dataDir string, create func(*os.Root, string) (io.WriteCloser, error), rename func(*os.Root, string, string) error) (err error) {
	if len(d.encoded) == 0 {
		return errors.New("persistence: unprepared accounting drop")
	}
	paths, err := ResolveAuthoredPaths(dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(paths.Root, 0o700); err != nil {
		return fmt.Errorf("persistence: create accounting root: %w", err)
	}
	root, err := os.OpenRoot(paths.Root)
	if err != nil {
		return fmt.Errorf("persistence: open accounting root: %w", err)
	}
	defer root.Close()
	for _, dir := range []string{"drops/tmp", "drops/new"} {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("persistence: create accounting queue: %w", err)
		}
	}
	checked, err := ResolveAuthoredPaths(dataDir)
	if err != nil {
		return err
	}
	if checked != paths {
		return errors.New("persistence: accounting root changed during publication")
	}
	name := filepath.Join("drops/new", d.WriteID()+".json")
	if info, statErr := root.Lstat(name); statErr == nil {
		if !info.Mode().IsRegular() {
			return ErrAccountingDropConflict
		}
		old, readErr := readDropFile(root, name, info)
		if readErr != nil {
			return readErr
		}
		if !bytes.Equal(old, d.encoded) {
			return ErrAccountingDropConflict
		}
		return nil
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("persistence: inspect published accounting drop: %w", statErr)
	}
	nonce, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("persistence: accounting temporary ID: %w", err)
	}
	temporary := filepath.Join("drops/tmp", d.WriteID()+"-"+nonce.String())
	file, err := create(root, temporary)
	if err != nil {
		return fmt.Errorf("persistence: create accounting drop: %w", err)
	}
	defer func() {
		if temporary == "" {
			return
		}
		if removeErr := root.Remove(temporary); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, fmt.Errorf("persistence: remove accounting temporary: %w", removeErr))
		}
	}()
	written, writeErr := file.Write(d.encoded)
	closeErr := file.Close()
	if writeErr == nil && written != len(d.encoded) {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("persistence: write/close accounting drop: %w", err)
	}
	if err := rename(root, temporary, name); err != nil {
		return fmt.Errorf("persistence: publish accounting drop: %w", err)
	}
	temporary = ""
	return nil
}

// readDropFile uses a rooted descriptor and checks the direct child before
// reading. Symlinks/nested paths are quarantined, never followed for content.
func readDropFile(root *os.Root, name string, before os.FileInfo) ([]byte, error) {
	if !before.Mode().IsRegular() || before.Size() > maxAuthoredFileBytes {
		return nil, errors.New("persistence: accounting input is not a bounded regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	current, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !current.Mode().IsRegular() || !os.SameFile(before, opened) || !os.SameFile(current, opened) {
		return nil, errors.New("persistence: accounting input changed during open")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxAuthoredFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAuthoredFileBytes {
		return nil, errors.New("persistence: accounting input exceeds authored file limit")
	}
	return data, nil
}
