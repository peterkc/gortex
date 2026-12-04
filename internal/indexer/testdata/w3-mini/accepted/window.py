"""Keep the actual Product phases under the existing exclusive guest runner."""

from dataclasses import dataclass
import os
from pathlib import Path
import platform
import re
import signal
import subprocess
import sys
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
from capture import SAFE_ENV, need, pin, save

GIB = 1 << 30
SESSION = Path("/usr/local/bin/gortex-dev-session")
LOCK = Path("/run/lock/gortex-dev-run.lock")
HOST = "gortex-dev-2"


class ProcessFailed(ValueError):
    """A supervised command exited nonzero; preserve its actual status."""

    def __init__(self, returncode: int):
        super().__init__(f"Product command exited {returncode}")
        self.returncode = returncode


@dataclass(frozen=True)
class Budget:
    power_start: int
    high_minutes: int
    cap_minutes: int

    def __post_init__(self):
        need(all(type(v) is int and v > 0 for v in vars(self).values()),
             "invalid epoch or minute budget")
        need(self.cap_minutes == ((13 * self.high_minutes + 99) // 100) * 10
             and 35 < self.cap_minutes <= 480, "invalid D84 cap or seal reserve")

    @property
    def work_deadline(self):
        return self.power_start + (self.cap_minutes - 35) * 60


def require_live():
    need(platform.system() == "Linux" and platform.machine() == "aarch64" and
         platform.node().split(".")[0] == HOST, "not the reviewed Linux ARM guest")


def exclusive_parent(argv, lock_info, command):
    # Canonical wrapper's `run` is exclusive unless --shared follows `run`.
    # It removes fd 8 from the child, but the wrapper still holds it.
    need(argv and Path(argv[0]).name == "bash" and
         argv[1:] == [str(SESSION), "run", "gortex-storage", "--", *command],
         "not the exact exclusive gortex-dev-session parent")
    need(any(re.fullmatch(r"lock:\s+\d+: FLOCK\s+ADVISORY\s+WRITE\s+.+",
                          line) for line in lock_info.splitlines()),
         "parent lacks exclusive flock")


def require_lock(command):
    pp = Path(f"/proc/{os.getppid()}")
    need((pp / "fd/8").resolve(strict=True) == LOCK.resolve(strict=True),
         "wrong native run lock")
    argv = os.fsdecode((pp / "cmdline").read_bytes()).rstrip("\0").split("\0")
    exclusive_parent(argv, (pp / "fdinfo/8").read_text(), command)


def run_locked(script, script_sha, args, budget):
    """Called only inside an already approved guest power window; no power actions."""
    require_live()
    need(budget.power_start <= time.time() < budget.work_deadline,
         "outside powered work window")
    pin(script, script_sha)
    cmd = [str(SESSION), "run", "gortex-storage", "--",
           "/usr/bin/python3", "-I", "-B", str(script), *args]
    # Leave the inner monitor time to cancel its phase and seal a failure.
    # The existing external provider stop remains in charge of power.
    seal_deadline = budget.power_start + (budget.cap_minutes - 15) * 60
    return supervised(cmd, script.parent, SAFE_ENV, None,
                      lambda: need(time.time() < seal_deadline,
                                   "exclusive seal cutoff"))


def supervised(cmd, cwd, env, log, guard):
    guard()
    with subprocess.Popen(cmd, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                          stdout=log, stderr=(subprocess.STDOUT if log else None),
                          start_new_session=True) as proc:
        try:
            while True:
                try:
                    code = proc.wait(timeout=0.5)
                except subprocess.TimeoutExpired:
                    guard()
                else:
                    guard()
                    return code
        finally:
            # Check the process group after the leader exits too. On Linux the
            # reviewed Go worker uses the same group as its test owner.
            for sig in (signal.SIGTERM, signal.SIGKILL):
                try:
                    os.killpg(proc.pid, sig)
                except ProcessLookupError:
                    break
                if sig == signal.SIGTERM:
                    try:
                        proc.wait(timeout=2)
                    except subprocess.TimeoutExpired:
                        pass


def usage(root):
    info = os.statvfs(root)
    return info.f_bavail * info.f_frsize, (info.f_blocks - info.f_bfree) * info.f_frsize


class Window:
    def __init__(self, root, budget):
        self.root = root
        self.budget = budget
        self.peak_rss = 0
        self.min_free = None

    @classmethod
    def open_locked(cls, root, budget, command):
        require_live()
        require_lock(command)
        need(budget.power_start <= time.time(), "power window has not started")
        window = cls(root, budget)
        window.require_room(77)
        return window

    def remaining(self):
        return self.budget.work_deadline - time.time()

    def require_room(self, floor):
        need(usage(self.root)[0] >= floor * GIB, f"needs {floor} GiB free")
        need(self.remaining() > 0, "powered work cutoff")

    def sample(self, allocated, peak_gib):
        free, now = usage(self.root)
        need(free >= 10 * GIB, "D20 10 GiB no-write floor")
        need(free >= 15 * GIB, "preventive 15 GiB floor")
        need(self.remaining() > 0, "powered work cutoff")
        need(now - allocated <= peak_gib * GIB, f"{peak_gib} GiB phase growth exceeded")
        clocks = subprocess.check_output(["/usr/bin/ps", "-eo", "rss="],
                                         env=SAFE_ENV, text=True, timeout=2)
        rss = sum(int(line) * 1024 for line in clocks.splitlines())
        need(rss <= 24 * GIB, "D20 aggregate RSS cap")
        self.peak_rss = max(rss, self.peak_rss)
        self.min_free = free if self.min_free is None else min(free, self.min_free)

    def run(self, cmd, cwd, env, log, *, peak_gib, kept_gib):
        _, allocated = usage(self.root)

        def guard():
            self.sample(allocated, peak_gib)

        def cancel(sig, _frame):
            raise InterruptedError(f"window cancelled by {signal.Signals(sig).name}")

        guard()
        restore = {sig: signal.signal(sig, cancel) for sig in (signal.SIGTERM, signal.SIGINT)}
        try:
            with log.open("xb") as stream:
                rc = supervised(cmd, cwd, env, stream, guard)
        finally:
            for sig, handler in restore.items():
                signal.signal(sig, handler)
        if rc != 0:
            raise ProcessFailed(rc)
        need(usage(self.root)[1] - allocated <= kept_gib * GIB,
             f"{kept_gib} GiB retained growth exceeded")
        save(cwd / "resources.json", {"peak_aggregate_rss": self.peak_rss,
                                      "min_free": self.min_free,
                                      "phase_end_ns": time.time_ns()})
        return rc
