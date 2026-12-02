"""Python-only transport control. Not a Go codec, not serving evidence."""
import struct
from pathlib import Path
import runpy

B = runpy.run_path(str(Path(__file__).with_name("build_fixture.py")))
key = B["key"]
read = B["read"]
ndjson = B["ndjson"]
sha = B["sha"]
b64 = B["b64"]
keys = B["L"]["COMPARE"]["key_strings"]


def enc_string(value):
    value = value.encode()
    return B["L"]["COMPARE"]["uvarint"](len(value)) + value


def wire(row):
    f, _, v = row
    if f == "N":
        return (b"1" + b"".join(enc_string(v.get(k, "")) for k in
                ("id", "kind", "name", "qual_name", "file_path")) + b"\0" * 4
                + b"".join(enc_string(v.get(k, "")) for k in ("language",
                    "repo_prefix", "workspace_id", "project_id", "absolute_file_path",
                    "origin")) + b"\0\0\0")
    return (b"2" + b"".join(enc_string(v[k]) for k in
            ("from", "to", "kind", "file_path"))
            + bytes([v["line"] * 2]) + struct.pack("<d", 0)
            + b"\0" * 3 + b"\0" + b"\0" * 4 + b"\0" * 3)


def phys(path, rows):
    ndjson(path, [[k.hex(), b64(v)] for k, v in sorted(rows.items())])


def physical(rows):
    return {key(r): wire(r) for r in rows}


def emit(request, scope):
    req, = read(request)
    held, live = req["held"], req["live"]
    seed, full, overlay, artifact = [req[k] for k in ("seed", "full", "overlay", "artifact")]
    raw = live + held
    main = live + [seed]
    pre = live + [artifact, overlay]
    restored = live + held + [artifact, seed]
    final = live + held + [artifact, full]
    markers = {}
    for row in held:
        k, value = key(row), wire(row)
        p = row[2]["file_path"]
        markers[(b"g!n" if row[0] == "N" else b"g!e") + k] = (
            enc_string(p) + value if row[0] == "N" else p.encode())
    for arm in B["ARMS"]:
        d = scope / arm
        d.mkdir()
        graphs = {"raw-admission": raw, "post-isolation": live,
                  "after-main": main, "pre-framework-1": pre,
                  "post-frameworks": pre, "post-restore": restored,
                  "published-manifest": [], "published-file_graph": [r for r in raw if r[0] == "N"],
                  "published-relations": restored, "published-contracts": final,
                  "published-derived": final, "publication": final}
        for cut, rows in graphs.items():
            rows = B["sorted_rows"](rows)
            ndjson(d / f"{cut}.ndjson", rows)
            p = physical(rows)
            if cut in {"raw-admission", "post-isolation", "after-main", "pre-framework-1", "post-frameworks"}:
                p.update(markers)
            if cut in {"pre-framework-1", "post-frameworks"}:
                cid = overlay[1]
                n = p[key(overlay)]
                for k, value in {keys(b"F", "go.mod", cid): cid.encode(),
                                keys(b"R", "", cid): cid.encode(),
                                keys(b"Mr", cid, "", "contract", cid): cid.encode() + len(n).to_bytes(8, "big")}.items():
                    p[k] = value
                for k in B["L"]["private_keys"]({cid: "go.mod"}, {}, keys)[0]:
                    p[b"g~" + k] = bytes.fromhex(sha(b"\1" + p[k]))
            if cut in B["P"]["STAGES"]:
                for r in rows:
                    if r[0] == "E":
                        del p[key(r)]
                        v = r[2]
                        p[keys(b"E\1",v["from"]) + (v["line"]+(1<<63)).to_bytes(8,"big") + bytes.fromhex(sha(key(r)))[:16]] = wire(r)
                p[keys(b"C", "revisions")] = b"\0" * 8
                p[b"W"] = b"fixture-witness"
                ndjson(d / (cut + "-witness.ndjson"), [B["witness"](cut)])
            phys(d / (cut + "-physical.ndjson.gz"), p)
