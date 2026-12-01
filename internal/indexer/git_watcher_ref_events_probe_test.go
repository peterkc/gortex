package indexer

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/thirdparty/fsnotify"
)

// THROWAWAY PROBE for gtx-7z57; not for merge. It logs every fsnotify event
// that an atomic loose-ref replacement produces, on two independent
// watchers: a file watch on refs/heads/main added exactly as GitWatcher adds
// it (fsw.Add(refPath)), and a directory watch on refs/heads, which reports
// every OS action under its mapped Op. Then it writes main in place, to see
// whether the file watch still reports changes after the replacement. It
// only logs; it fails only on setup errors.
func TestProbeGitRefAtomicReplacementEvents(t *testing.T) {
	heads := filepath.Join(t.TempDir(), "refs", "heads")
	if err := os.MkdirAll(heads, 0o755); err != nil {
		t.Fatal(err)
	}
	activeRef := filepath.Join(heads, "main")
	if err := os.WriteFile(activeRef, []byte(strings.Repeat("0", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	var mu sync.Mutex
	var lines []string
	logEvents := func(label string, w *fsnotify.Watcher, done <-chan struct{}, wg *sync.WaitGroup) {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				mu.Lock()
				lines = append(lines, label+" "+time.Since(start).Round(time.Microsecond).String()+" "+ev.String())
				mu.Unlock()
			case err, ok := <-w.Errors:
				if !ok {
					return
				}
				mu.Lock()
				lines = append(lines, label+" "+time.Since(start).Round(time.Microsecond).String()+" ERROR "+err.Error())
				mu.Unlock()
			}
		}
	}
	mark := func(phase string) {
		mu.Lock()
		lines = append(lines, "---- "+time.Since(start).Round(time.Microsecond).String()+" "+phase)
		mu.Unlock()
	}

	fileWatch, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	dirWatch, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	if err := fileWatch.Add(activeRef); err != nil {
		t.Fatal(err)
	}
	if err := dirWatch.Add(heads); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go logEvents("file", fileWatch, done, &wg)
	go logEvents("dir ", dirWatch, done, &wg)

	replace := func(digit string) {
		replacement := filepath.Join(heads, ".main-replacement")
		mark("write " + filepath.Base(replacement))
		if err := os.WriteFile(replacement, []byte(strings.Repeat(digit, 40)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mark("rename over main")
		if err := os.Rename(replacement, activeRef); err != nil {
			t.Fatal(err)
		}
	}
	replace("1")
	time.Sleep(2 * time.Second)
	mark("write main in place")
	if err := os.WriteFile(activeRef, []byte(strings.Repeat("2", 40)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	replace("3")
	time.Sleep(2 * time.Second)
	mark("end; file watch list " + strings.Join(fileWatch.WatchList(), ","))

	close(done)
	_ = fileWatch.Close()
	_ = dirWatch.Close()
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("PROBE os=%s/%s go=%s, %d lines:\n%s", runtime.GOOS, runtime.GOARCH, runtime.Version(), len(lines), strings.Join(lines, "\n"))
}
