package store_pebble

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Process-local receipt clocks deliberately do not survive a store close or
// enter the seal. Restart invalidates every job that held one of these clocks.
type contractReceiptWriteSequence struct {
	mu      sync.Mutex
	seq     map[contractReceiptWriteKey]uint64
	settled map[contractReceiptWriteKey]uint64
	// writing holds the write seq that opened each open core-write window.
	writing map[contractReceiptWriteKey]uint64
	// openedAt holds when each open window opened; closed holds when each
	// path's last window opened and closed.
	openedAt map[contractReceiptWriteKey]time.Time
	closed   map[contractReceiptWriteKey]contractCoreWindowSpan
	closes   map[contractReceiptWriteKey][]contractCoreWindowSpan
	gaps     map[contractReceiptWriteKey][]ContractCoreWindowGap
	// orphaned holds the opener seq of each window a failed mutation left
	// open, and when it was marked.
	orphaned map[contractReceiptWriteKey]contractCoreOrphan
	repos    map[string]*contractReceiptWriteBracket
	events   uint64
	changed  chan struct{}
	// orphanEvents counts orphan marks; orphanChanged is closed by the next.
	orphanEvents  uint64
	orphanChanged chan struct{}
	// now replaces time.Now in tests.
	now func() time.Time
}

// contractCoreOrphan is one orphan mark: the seq of the window it names.
type contractCoreOrphan struct {
	seq uint64
	at  time.Time
}

// contractCoreWindowSpan is when one closed core-write window opened and
// closed.
type contractCoreWindowSpan struct {
	opened, closed time.Time
	seq            uint64
}

// contractCoreWindowGapRing bounds the gaps kept per path.
const contractCoreWindowGapRing = 16

type ContractCoreWindowGap = storage.ContractCoreWindowGap

func (w *contractReceiptWriteSequence) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// openLocked opens key's core-write window at seq. A window opened after the
// path's previous one closed records the gap between them; one opened again
// while it is open records nothing.
func (w *contractReceiptWriteSequence) openLocked(key contractReceiptWriteKey, seq uint64, at time.Time) {
	if w.openedAt == nil {
		w.openedAt = make(map[contractReceiptWriteKey]time.Time)
	}
	if _, open := w.writing[key]; !open {
		if last, ok := w.closed[key]; ok {
			if w.gaps == nil {
				w.gaps = make(map[contractReceiptWriteKey][]ContractCoreWindowGap)
			}
			ring := append(w.gaps[key], ContractCoreWindowGap{Path: key.path, Checkout: key.checkout, ClosedAt: last.closed, Seq: seq, OpenedAt: at,
				Quiet: at.Sub(last.closed), OpenPrev: last.closed.Sub(last.opened)})
			if len(ring) > contractCoreWindowGapRing {
				ring = slices.Delete(ring, 0, len(ring)-contractCoreWindowGapRing)
			}
			w.gaps[key] = ring
		}
	}
	w.writing[key] = seq
	w.openedAt[key] = at
}

// closeLocked closes key's open core-write window at at, and drops the
// path's orphan mark.
func (w *contractReceiptWriteSequence) closeLocked(key contractReceiptWriteKey, at time.Time) {
	delete(w.orphaned, key)
	if _, open := w.writing[key]; !open {
		return
	}
	if w.closed == nil {
		w.closed = make(map[contractReceiptWriteKey]contractCoreWindowSpan)
	}
	span := contractCoreWindowSpan{opened: w.openedAt[key], closed: at, seq: w.writing[key]}
	w.closed[key] = span
	if w.closes == nil {
		w.closes = make(map[contractReceiptWriteKey][]contractCoreWindowSpan)
	}
	history := append(w.closes[key], span)
	if len(history) > contractCoreWindowGapRing {
		history = slices.Delete(history, 0, len(history)-contractCoreWindowGapRing)
	}
	w.closes[key] = history
	delete(w.writing, key)
	delete(w.openedAt, key)
}

// contractCoreWindow is what one receipt write does to the core-write windows
// of the paths it writes.
type contractCoreWindow int

const (
	contractCoreWindowKept contractCoreWindow = iota
	// contractCoreWindowOpened stages unaccepted rows ahead of their
	// mutation's core writes and opens their windows as it begins.
	contractCoreWindowOpened
	// contractCoreWindowClosed accepts staged rows and closes their windows
	// once it commits.
	contractCoreWindowClosed
)

// notifyLocked advances the event counter and wakes its waiters.
func (w *contractReceiptWriteSequence) notifyLocked() {
	w.events++
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
}

type contractReceiptWriteKey struct{ repo, checkout, path string }

type contractReceiptWriteBracket struct{ begun, done uint64 }

// beginContractReceiptWrites bumps the begun counter of every repository
// written and the seq of every path written, opens the core-write windows of
// staged unaccepted rows when window says so, and returns the matching done
// bump. The caller holds the write gate and defers done past its commit or
// rollback, reporting whether it committed: an accepting write closes its
// rows' windows only then.
func (s *store) beginContractReceiptWrites(rows []graph.ContractBoundaryReceipt, window contractCoreWindow) func(committed bool) {
	if len(rows) == 0 {
		return func(bool) {}
	}
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seq == nil {
		w.seq = make(map[contractReceiptWriteKey]uint64)
		w.repos = make(map[string]*contractReceiptWriteBracket)
	}
	if w.writing == nil {
		w.writing = make(map[contractReceiptWriteKey]uint64)
	}
	var repos []string
	bump := func(key contractReceiptWriteKey) {
		w.seq[key]++
		if !slices.Contains(repos, key.repo) {
			repos = append(repos, key.repo)
		}
	}
	opened := w.clock()
	for _, row := range rows {
		key := contractReceiptWriteKey{row.RepoPrefix, row.CheckoutID, row.FilePath}
		bump(key)
		if window == contractCoreWindowOpened && !row.Accepted {
			w.openLocked(key, w.seq[key], opened)
		}
	}
	for _, repo := range repos {
		bracket := w.repos[repo]
		if bracket == nil {
			bracket = &contractReceiptWriteBracket{}
			w.repos[repo] = bracket
		}
		bracket.begun++
	}
	return func(committed bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if committed && window == contractCoreWindowClosed {
			// The window closes when the accept commits, not when it began.
			closed := w.clock()
			for _, row := range rows {
				w.closeLocked(contractReceiptWriteKey{row.RepoPrefix, row.CheckoutID, row.FilePath}, closed)
			}
		}
		for _, repo := range repos {
			w.repos[repo].done++
		}
		w.notifyLocked()
	}
}

// EndContractCoreWrites closes the core-write windows one repository and
// actor's mutation opened at the given write seqs: its body ended every core
// write of those paths. A path written again since keeps its newer window.
// Closing moves no row, so the repository's bracket steps as a write would,
// and waiters are woken.
func (s *store) EndContractCoreWrites(repo, checkout string, seqs map[string]uint64) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	closed := false
	at := w.clock()
	for path, seq := range seqs {
		key := contractReceiptWriteKey{repo, checkout, path}
		if seq == 0 || w.writing[key] != seq {
			continue
		}
		w.closeLocked(key, at)
		closed = true
	}
	if !closed {
		return
	}
	if bracket := w.repos[repo]; bracket != nil {
		bracket.begun++
		bracket.done++
	}
	w.notifyLocked()
}

// SettleContractReceiptWrites marks one repository and actor's receipts
// settled at the given write seqs: the mutation that wrote them completed its
// core writes without accepting them. A path written again since keeps its
// newer, unsettled seq. A settled path's window closes with the settle, in
// the one event that announces both. Settling moves no row, so the
// repository's bracket steps as a write would: a full scan taken before the
// settle is never reused for one after it.
func (s *store) SettleContractReceiptWrites(repo, checkout string, seqs map[string]uint64) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	settled := false
	at := w.clock()
	for path, seq := range seqs {
		key := contractReceiptWriteKey{repo, checkout, path}
		if seq == 0 || w.seq[key] != seq {
			continue
		}
		if w.settled == nil {
			w.settled = make(map[contractReceiptWriteKey]uint64)
		}
		w.settled[key] = seq
		if w.writing[key] == seq {
			w.closeLocked(key, at)
		}
		settled = true
	}
	if !settled {
		return
	}
	if bracket := w.repos[repo]; bracket != nil {
		bracket.begun++
		bracket.done++
	}
	w.notifyLocked()
}

// ContractReceiptWriteState is one path's write seq, whether the mutation
// that wrote it settled it, and whether a core-write window of the path is
// open.
type ContractReceiptWriteState = storage.ContractReceiptWriteState

// ContractReceiptWriteStates returns the write state of each path of one
// repository and actor. A path never written in this process has seq 0, is
// not settled and has no open window.
func (s *store) ContractReceiptWriteStates(repo, checkout string, paths []string) map[string]ContractReceiptWriteState {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]ContractReceiptWriteState, len(paths))
	for _, path := range paths {
		key := contractReceiptWriteKey{repo, checkout, path}
		seq := w.seq[key]
		_, writing := w.writing[key]
		out[path] = ContractReceiptWriteState{Seq: seq, Settled: seq > 0 && w.settled[key] == seq, Writing: writing}
	}
	return out
}

// ContractReceiptEvents returns the count of ended receipt writes and settles
// in this process, and a channel closed by the next one.
func (s *store) ContractReceiptEvents() (uint64, <-chan struct{}) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.changed == nil {
		w.changed = make(chan struct{})
	}
	return w.events, w.changed
}

// ContractReceiptWriteSample reports how many receipt write transactions of a
// repository have begun and how many have ended. begun == done means none is
// in flight. Scans take it before reading any row.
func (s *store) ContractReceiptWriteSample(repo string) (begun, done uint64) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	if bracket := w.repos[repo]; bracket != nil {
		return bracket.begun, bracket.done
	}
	return 0, 0
}

// ContractReceiptWriteSeqs returns the write seq of each path of one
// repository and actor. A path never written in this process has seq 0.
func (s *store) ContractReceiptWriteSeqs(repo, checkout string, paths []string) map[string]uint64 {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]uint64, len(paths))
	for _, path := range paths {
		out[path] = w.seq[contractReceiptWriteKey{repo, checkout, path}]
	}
	return out
}

// ContractCoreWindow is one open core-write window of a primary path: the
// write seq that opened it and when. MarkedAt is when a failed mutation
// marked it orphaned, zero for a window not marked.
type ContractCoreWindow = storage.ContractCoreWindow

// OrphanContractCoreWrites marks the core-write windows one repository and
// actor's mutation opened at the given write seqs and left open: its body
// failed after staging their receipts, and nothing of it will close them. A
// path written again since keeps its newer window unmarked. Marking moves no
// row and closes nothing; it wakes ContractCoreOrphanEvents waiters.
func (s *store) OrphanContractCoreWrites(repo, checkout string, seqs map[string]uint64) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	at := w.clock()
	marked := false
	for path, seq := range seqs {
		key := contractReceiptWriteKey{repo, checkout, path}
		if seq == 0 || w.writing[key] != seq {
			continue
		}
		if w.orphaned == nil {
			w.orphaned = make(map[contractReceiptWriteKey]contractCoreOrphan)
		}
		w.orphaned[key] = contractCoreOrphan{seq: seq, at: at}
		marked = true
	}
	if !marked {
		return
	}
	w.orphanEvents++
	if w.orphanChanged != nil {
		close(w.orphanChanged)
		w.orphanChanged = nil
	}
}

// ContractCoreOrphanEvents returns the count of orphan marks in this process
// and a channel closed by the next one.
func (s *store) ContractCoreOrphanEvents() (uint64, <-chan struct{}) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.orphanChanged == nil {
		w.orphanChanged = make(chan struct{})
	}
	return w.orphanEvents, w.orphanChanged
}

// OpenContractCoreWindows returns every open core-write window of one
// repository's primary paths, by checkout then path. Every primary window
// opens under the repository's mutation lane, so a caller holding that lane
// sees only windows nothing is still writing in.
func (s *store) OpenContractCoreWindows(repo string) []ContractCoreWindow {
	return s.contractCoreWindows(repo, false)
}

// OrphanedContractCoreWindows returns the open windows of one repository a
// failed mutation marked orphaned, by checkout then path.
func (s *store) OrphanedContractCoreWindows(repo string) []ContractCoreWindow {
	return s.contractCoreWindows(repo, true)
}

func (s *store) contractCoreWindows(repo string, orphanedOnly bool) []ContractCoreWindow {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []ContractCoreWindow
	for key, seq := range w.writing {
		if key.repo != repo {
			continue
		}
		window := ContractCoreWindow{Checkout: key.checkout, Path: key.path, OpenerSeq: seq, OpenedAt: w.openedAt[key]}
		if mark, ok := w.orphaned[key]; ok && mark.seq == seq {
			window.MarkedAt = mark.at
		} else if orphanedOnly {
			continue
		}
		out = append(out, window)
	}
	slices.SortFunc(out, func(a, b ContractCoreWindow) int {
		if a.Checkout != b.Checkout {
			return strings.Compare(a.Checkout, b.Checkout)
		}
		return strings.Compare(a.Path, b.Path)
	})
	return out
}

// ContractCoreWindowGaps returns the recorded quiet gaps of one repository's
// primary paths whose window opened at or after since, oldest first per path,
// paths in the order given. Each path keeps only its latest gaps.
func (s *store) ContractCoreWindowGaps(repo string, paths []string, since time.Time) []ContractCoreWindowGap {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []ContractCoreWindowGap
	for _, path := range paths {
		for _, gap := range w.gaps[contractReceiptWriteKey{repo, "", path}] {
			if !gap.OpenedAt.Before(since) {
				out = append(out, gap)
			}
		}
	}
	return out
}

// ContractCoreWindowClosedAt returns the recorded close of the exact window
// opened at seq. A later window is never evidence for an earlier close; a
// close outside the bounded history is reported missing.
func (s *store) ContractCoreWindowClosedAt(repo, checkout, path string, seq uint64) (time.Time, bool) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, span := range w.closes[contractReceiptWriteKey{repo, checkout, path}] {
		if span.seq == seq {
			return span.closed, true
		}
	}
	return time.Time{}, false
}

// ContractCoreWindowClose is one bounded-history close used to associate a
// proof interval with a writer's next open, or identify a censored gap.
type ContractCoreWindowClose = storage.ContractCoreWindowClose

// ContractCoreWindowLastClose returns the newest retained close at or before
// the bound for one path, without substituting a later event.
func (s *store) ContractCoreWindowLastClose(repo, checkout, path string, before time.Time) (ContractCoreWindowClose, bool) {
	w := &s.contractWrites
	w.mu.Lock()
	defer w.mu.Unlock()
	history := w.closes[contractReceiptWriteKey{repo, checkout, path}]
	for i := len(history) - 1; i >= 0; i-- {
		span := history[i]
		if !span.closed.After(before) {
			return ContractCoreWindowClose{Repo: repo, Checkout: checkout, Path: path, OpenerSeq: span.seq, ClosedAtNS: span.closed.UnixNano()}, true
		}
	}
	return ContractCoreWindowClose{}, false
}
