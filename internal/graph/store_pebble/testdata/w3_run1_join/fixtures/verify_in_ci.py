"""Run the complete synthetic fixture through the actual pinned Go codecs."""
import argparse
import hashlib
from pathlib import Path
import runpy
import subprocess
import tempfile

HERE = Path(__file__).resolve().parent
B = runpy.run_path(str(HERE / "build_fixture.py"))


def invoke_writer(binary, request, scope):
    selector = "TestW3K3Run1FixtureWire"
    proc = subprocess.run([str(binary), "-test.run=^" + selector + "$",
        "-test.v", "-test.count=1", "-test.timeout=2m",
        "-w3-run1-fixture-spec=" + str(request),
        "-w3-run1-fixture-scope=" + str(scope)], check=False,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=150)
    print(proc.stdout.decode())
    if proc.returncode or b"--- PASS: TestW3K3Run1FixtureWire (" not in proc.stdout:
        raise RuntimeError("synthetic Go writer did not pass")


def print_failed_codecs(proof):
    for arm in B["ARMS"]:
        generated = proof / "generated" / arm
        for status in sorted(generated.glob("*-exit.txt")):
            code = int(status.read_text())
            if code == 0:
                continue
            path = status.with_name(status.name.removesuffix("-exit.txt") + "-stdout.log")
            with path.open("rb") as stream:
                stream.seek(max(0, path.stat().st_size - 16 * 1024))
                tail = stream.read(16 * 1024).splitlines()[-200:]
            print(f"{arm}/{path.name}: child exit {code}; stdout/stderr tail", flush=True)
            print(b"\n".join(tail).decode("utf-8", errors="replace"), flush=True)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("codec_binary", type=Path)
    args = cli.parse_args()
    binary = args.codec_binary.resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="run1-synthetic-") as temp:
        root = Path(temp).resolve(strict=True)
        with binary.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()

        def emit(request, scope):
            invoke_writer(binary, request, scope)

        guest, seal = B["make"](root / "guest", emit_wire=emit)
        # Force actual no-write behavior: each source is immutable by mode.
        for p in (root / "guest" / "receipts").glob("**/*"):
            if p.is_file(): p.chmod(0o400)
        guest.chmod(0o400)
        proof = root / "proof"
        try:
            result = B["J"]["_join"](guest, seal, proof, binary, digest,
                                    fixture_only=True)
        except ValueError:
            print_failed_codecs(proof)
            raise
        assert result["status"] == "synthetic-joined-control"
        assert result["fixture_only"] is True
        assert result["strict_after_main_stop"] is True
        assert result["serving_credit"] is result["readiness_credit"] is False
        for arm in B["ARMS"]:
            assert len(result["ordinary"][arm + "-after-main"]["private_absence"]) == 8
            arm_result = result["serving"][arm]
            assert arm_result["spring"]["ordinary_prewrite_n_e_t"] == [1, 0, 0]
            assert arm_result["spring"]["unchanged_ordinary_calls"] == 1
            assert arm_result["spring"]["old_node_journal_rows"] == 1
            assert arm_result["spring"]["manifest_artifacts"] == 1
            assert arm_result["spring"]["origins"] == 11
            assert result["ordinary"][arm + "-publication"]["exit"] == 0
            assert result["d72_coverage"][arm]["scope_calls"] == 6
            for cut, proof in arm_result["projection"].items():
                assert proof["checked_rows"]["N"] == 11
                assert proof["e1_e2_e3_e4_e5"][:2] == [3, 3]
        print("RUN1_SYNTHETIC_JOIN PASS (two arms; six actual codec invocations; no corpus credit)")


if __name__ == "__main__":
    main()
