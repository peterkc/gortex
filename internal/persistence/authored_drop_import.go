package persistence

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const accountingImportFiles = 64

type accountingApplier interface{ ApplyAccounting(AccountingBatch) error }

// AuthoredDropImporter serializes scans for one daemon owner. It never opens a
// database. A commit with an unknown outcome blocks this instance until a new
// owner reopens/reconciles the lifetime markers.
type AuthoredDropImporter struct {
	mu          sync.Mutex
	dataDir     string
	records     accountingApplier
	blocked     error
	lastCleanup time.Time
	rename      func(*os.Root, string, string) error
}

type AccountingImportResult struct {
	Completed        int
	Quarantined      int
	RemovedTemporary int
}

func NewAuthoredDropImporter(dataDir string, records accountingApplier) *AuthoredDropImporter {
	return &AuthoredDropImporter{dataDir: dataDir, records: records, rename: (*os.Root).Rename}
}

type queuedAccountingDrop struct {
	drop AccountingDrop
	name string
	info os.FileInfo
}

// Import performs one bounded batch. new/ is uncapped; unselected entries stay
// queued for the next serving scan. bad/ contents are never opened or retried.
func (i *AuthoredDropImporter) Import(ctx context.Context, now time.Time) (out AccountingImportResult, err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.blocked != nil {
		return out, i.blocked
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	paths, err := ResolveAuthoredPaths(i.dataDir)
	if err != nil {
		return out, err
	}
	root, err := os.OpenRoot(paths.Root)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("persistence: open accounting import root: %w", err)
	}
	defer root.Close()
	if i.lastCleanup.IsZero() || now.Sub(i.lastCleanup) >= time.Hour {
		out.RemovedTemporary, err = cleanupAccountingTmp(ctx, root, now)
		if err != nil {
			return out, err
		}
		i.lastCleanup = now
	}
	directory, err := root.Open("drops/new")
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("persistence: open pending accounting drops: %w", err)
	}
	defer directory.Close()
	entries, err := directory.ReadDir(accountingImportFiles)
	if err != nil && !errors.Is(err, io.EOF) {
		return out, err
	}
	var items []queuedAccountingDrop
	var totalBytes int64
	var failures []error
	quarantine := func(name string) {
		if err := i.quarantine(root, name); err != nil {
			failures = append(failures, err)
			return
		}
		out.Quarantined++
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return out, errors.Join(append(failures, err)...)
		}
		name := filepath.Join("drops/new", entry.Name())
		info, err := root.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		id, idErr := uuid.Parse(strings.TrimSuffix(entry.Name(), ".json"))
		if !info.Mode().IsRegular() || info.Size() > maxAuthoredFileBytes || idErr != nil || id.Version() != 7 || id.String()+".json" != entry.Name() {
			quarantine(name)
			continue
		}
		if len(items) != 0 && totalBytes+info.Size() > maxAuthoredFileBytes {
			break
		}
		data, err := readDropFile(root, name, info)
		if err != nil {
			failures = append(failures, fmt.Errorf("persistence: read accounting drop %s: %w", entry.Name(), err))
			continue
		}
		drop, err := parseAccountingDrop(data)
		if err != nil || drop.WriteID()+".json" != entry.Name() {
			quarantine(name)
			continue
		}
		items = append(items, queuedAccountingDrop{drop: drop, name: name, info: info})
		totalBytes += int64(len(data))
	}
	for len(items) != 0 {
		batch := AccountingBatch{Drops: make([]AccountingDrop, 0, len(items))}
		for _, item := range items {
			batch.Drops = append(batch.Drops, item.drop)
		}
		applyErr := i.records.ApplyAccounting(batch)
		if applyErr == nil {
			break
		}
		if errors.Is(applyErr, ErrAccountingCommitUncertain) {
			i.blocked = applyErr
			return out, errors.Join(append(failures, applyErr)...)
		}
		var conflict *AccountingDropConflictError
		if errors.As(applyErr, &conflict) {
			removed := false
			for n, item := range items {
				if item.drop.WriteID() != conflict.WriteID {
					continue
				}
				if err := i.quarantine(root, item.name); err != nil {
					return out, errors.Join(append(failures, err)...)
				}
				out.Quarantined++
				items = append(items[:n], items[n+1:]...)
				removed = true
				break
			}
			if removed {
				continue
			} // prior transaction rolled back; finite candidate set
		}
		return out, errors.Join(append(failures, applyErr)...)
	}
	for _, item := range items {
		current, statErr := root.Lstat(item.name)
		if statErr != nil {
			failures = append(failures, fmt.Errorf("persistence: inspect imported accounting drop: %w", statErr))
			continue
		}
		if !current.Mode().IsRegular() || !os.SameFile(item.info, current) {
			failures = append(failures, fmt.Errorf("persistence: imported accounting drop changed before removal: %s", item.name))
			continue
		}
		if err := root.Remove(item.name); err != nil {
			failures = append(failures, fmt.Errorf("persistence: remove imported accounting drop: %w", err))
			continue
		}
		out.Completed++
	}
	return out, errors.Join(failures...)
}

func (i *AuthoredDropImporter) quarantine(root *os.Root, name string) error {
	if err := root.MkdirAll("drops/bad", 0o700); err != nil {
		return fmt.Errorf("persistence: create accounting quarantine: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	slot := filepath.Join("drops/bad", id.String())
	// A fresh exclusive directory means rename cannot overwrite old evidence,
	// including when the refused entry is a directory or a symlink.
	if err := root.Mkdir(slot, 0o700); err != nil {
		return fmt.Errorf("persistence: reserve accounting quarantine: %w", err)
	}
	if err := i.rename(root, name, filepath.Join(slot, "entry")); err != nil {
		return errors.Join(fmt.Errorf("persistence: quarantine accounting drop: %w", err), root.Remove(slot))
	}
	return nil
}

func cleanupAccountingTmp(ctx context.Context, root *os.Root, now time.Time) (int, error) {
	directory, err := root.Open("drops/tmp")
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("persistence: open accounting temporary queue: %w", err)
	}
	defer directory.Close()
	removed := 0
	for {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		entries, err := directory.ReadDir(accountingImportFiles)
		if err != nil && !errors.Is(err, io.EOF) {
			return removed, err
		}
		for _, entry := range entries {
			name := filepath.Join("drops/tmp", entry.Name())
			info, err := root.Lstat(name)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return removed, err
			}
			if !info.Mode().IsRegular() || now.Sub(info.ModTime()) <= 36*time.Hour {
				continue
			}
			if err := root.Remove(name); err != nil {
				return removed, fmt.Errorf("persistence: remove expired accounting temporary: %w", err)
			}
			removed++
		}
		if errors.Is(err, io.EOF) {
			return removed, nil
		}
	}
}

// AccountingQueueStatus counts entries, without parsing/importing or creating
// anything. Quarantined evidence yields one aggregate doctor diagnostic.
type AccountingQueueStatus struct {
	Pending     int    `json:"pending"`
	Quarantined int    `json:"quarantined"`
	Diagnostic  string `json:"diagnostic,omitempty"`
}

func ReadAccountingQueueStatus(dataDir string) (AccountingQueueStatus, error) {
	paths, err := ResolveAuthoredPaths(dataDir)
	if err != nil {
		return AccountingQueueStatus{}, err
	}
	root, err := os.OpenRoot(paths.Root)
	if os.IsNotExist(err) {
		return AccountingQueueStatus{}, nil
	}
	if err != nil {
		return AccountingQueueStatus{}, err
	}
	defer root.Close()
	pending, err := countAccountingEntries(root, "drops/new")
	if err != nil {
		return AccountingQueueStatus{}, err
	}
	quarantined, err := countAccountingEntries(root, "drops/bad")
	if err != nil {
		return AccountingQueueStatus{}, err
	}
	out := AccountingQueueStatus{Pending: pending, Quarantined: quarantined}
	if quarantined != 0 {
		out.Diagnostic = fmt.Sprintf("%d accounting drops quarantined in authored/drops/bad; inspect preserved evidence", quarantined)
	}
	return out, nil
}

func countAccountingEntries(root *os.Root, name string) (int, error) {
	directory, err := root.Open(name)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer directory.Close()
	total := 0
	for {
		names, err := directory.Readdirnames(accountingImportFiles)
		total += len(names)
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}
