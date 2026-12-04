// Packet-v2 disposable Linux observer.
package w3selfeqprobe

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
)

var rssFailed atomic.Bool

// RecordRSSFailure marks an observer failure without changing crashpool control flow.
func RecordRSSFailure() { rssFailed.Store(true) }

func CheckRSS() error {
	if rssFailed.Load() {
		return errors.New("W3 parse RSS observer failed")
	}
	return nil
}

func RSS(role, event string, cmd *exec.Cmd) (err error) {
	out := os.Getenv("W3_OUT")
	if out == "" {
		return nil
	}
	data := map[string]any{"role": role, "event": event, "pid": cmd.Process.Pid, "owner_pid": os.Getpid()}
	if event == "exit" {
		usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage)
		if !ok || usage == nil || usage.Maxrss <= 0 {
			return errors.New("missing Linux child max RSS")
		}
		data["peak_rss_bytes"] = uint64(usage.Maxrss) * 1024
		data["exit_code"] = cmd.ProcessState.ExitCode()
	}
	f, err := os.OpenFile(filepath.Join(out, "process-rss.ndjson"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return json.NewEncoder(f).Encode(data)
}

// WorkerHWM reads the process's own high-water mark. Wait4 may include
// descendants; the reaped receipt is used independently to prove lifecycle.
func WorkerHWM() error {
	if err := CheckRSS(); err != nil {
		return err
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[0] != "VmHWM:" || fields[2] != "kB" {
			continue
		}
		kib, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || kib == 0 || kib > ^uint64(0)/1024 {
			return errors.New("invalid Linux worker VmHWM")
		}
		f, err := os.OpenFile(filepath.Join(os.Getenv("W3_OUT"), "worker-hwm.ndjson"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		err = json.NewEncoder(f).Encode(map[string]any{"pid": os.Getpid(), "peak_rss_bytes": kib * 1024})
		return errors.Join(err, f.Close())
	}
	return errors.New("missing Linux worker VmHWM")
}
