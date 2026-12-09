"""Materialize the exact Linux compiler binaries from already downloaded archives."""
import argparse
import base64
import hashlib
import json
from pathlib import Path
import tarfile


def materialize(archive: Path, members: dict, output: Path) -> None:
    with tarfile.open(archive, mode="r:*") as tar:
        for name, (expected, relative, mode, cap) in members.items():
            member = tar.getmember(name)
            if not member.isfile() or not 0 < member.size <= cap:
                raise ValueError(f"invalid tar member {name}")
            with tar.extractfile(member) as stream:
                data = stream.read(cap + 1)
            if len(data) != member.size or (expected is not None and
                    hashlib.sha256(data).hexdigest() != expected):
                raise ValueError(f"wrong tar member {name}")
            path = output / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            with path.open("xb") as file:
                file.write(data)
            path.chmod(mode)


def main() -> None:
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("roster", type=Path)
    cli.add_argument("node", type=Path)
    cli.add_argument("typescript", type=Path)
    cli.add_argument("destination", type=Path)
    args = cli.parse_args()
    p = json.loads((args.roster / "ts-toolchain.json").read_bytes())
    node_name = args.node.name
    if (node_name not in p["node"]["linux_tar_xz"] or
            args.node.stat().st_size > 64 << 20 or
            hashlib.sha256(args.node.read_bytes()).hexdigest() !=
            p["node"]["linux_tar_xz"][node_name]):
        raise ValueError("wrong Node archive")
    if args.typescript.stat().st_size != p["archive_bytes"]:
        raise ValueError("wrong TS archive size")
    ts = args.typescript.read_bytes()
    sri = "sha512-" + base64.b64encode(hashlib.sha512(ts).digest()).decode()
    if sri != p["integrity"] or hashlib.sha256(ts).hexdigest() != p["archive_sha256"]:
        raise ValueError("wrong TS archive integrity")
    args.destination.mkdir()
    node_member = node_name.removesuffix(".tar.xz") + "/bin/node"
    materialize(args.node, {node_member: (None, "node", 0o700, 200 << 20)},
                args.destination)
    materialize(args.typescript, {k: (h, k, 0o600, 20 << 20)
                for k, h in p["compiler_and_lib_sha256"].items()}, args.destination)


if __name__ == "__main__":
    main()
