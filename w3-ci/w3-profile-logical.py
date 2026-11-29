"""Export comparable logical D86 families. Original store-specific rows remain separate."""
import argparse
import gzip
import itertools
import json
import sqlite3
from contextlib import closing
from pathlib import Path

ADJ = {"out kind", "in kind", "out total", "in total"}
COUNTS = ADJ | {"nodes", "edges", "repo", "repo edges", "node kind", "edge kind", "language", "repo language", "repo kind"}


def product(arm):
    with gzip.open(arm / "profile-families.ndjson.gz", "rt") as rows:
        for line in rows:
            family, key, val = json.loads(line)
            if family == "counter" and key[0] not in COUNTS:
                continue  # byte size, revision and backend-only fields remain in original
            if family == "doc":
                if not val["NodePresent"] or val["ID"] != key:
                    raise ValueError(f"bad published doc: {key}")
                for term in val["Terms"] or []:
                    yield "doc-term", [key, term["Text"]], term["Freq"]
                val = [val[k] for k in ("Repo", "Path", "Name", "Kind", "Length")]
            elif family == "prefix-df":
                val, prefix_id = val
                if prefix_id <= 0:
                    raise ValueError("invalid prefix ID")
            yield family,key,val


def native(db, focus):
    # Each database is complete and closed before this read. SQLite's FTS5
    # instance vocabulary is the source of term frequencies and membership.
    db.execute("create virtual table temp.w3_vocab using fts5vocab(main,symbol_fts,instance)")
    db.execute("create temp table freq as select doc,term,count(*) as n from w3_vocab group by doc,term")
    db.execute("create index temp.freq_doc on freq(doc)")
    db.execute("create temp table docs as select f.rowid as rid,f.node_id,n.repo_prefix,n.file_path,n.name,n.kind from symbol_fts f left join nodes n on n.id=f.node_id and n.view_gen=0")
    db.execute("create unique index temp.docs_rid on docs(rid)")
    def path_of(file, repo):
        return file.replace("\\", "/").removeprefix(repo + "/") if repo else file.replace("\\", "/")
    nrows = 0
    ntokens = 0
    repos = set()
    for rid, key, repo, path, sym, kind, n in db.execute("select docs.*, coalesce(sum(n),0) from docs left join freq on doc=rid group by rid order by rid"):
        if kind is None:
            raise ValueError(f"unbound native FTS owner: {key}")
        yield "doc", key, [repo,path_of(path,repo),sym,kind,n]
        ntokens += n
        nrows += 1
        repos.add(repo)
    yield "stats","global",{"Rows":nrows,"Tokens":ntokens,"Count":nrows,"Repos":sorted(repos)}
    for key,repo,path,term,n in db.execute("select node_id,repo_prefix,file_path,term,n from docs join freq on rid=doc order by rid,term"):
        yield "doc-term",[key,term],n
        yield "posting",[repo,term,path_of(path,repo),key],True
    for repo,term in db.execute("select distinct repo_prefix,term from docs join freq on rid=doc"):
        yield "term",[repo,term],term
    # ASCII prefix statistics mirror the native FTS prefix DF by counting
    # DISTINCT documents, not distinct indexed terms. Spill per-prefix sums.
    db.execute("create temp table df(p text primary key, n integer not null) without rowid")
    term_rows = db.execute("select doc,term from freq order by doc,term")
    for _, group in itertools.groupby(term_rows, lambda row: row[0]):
        seen = set()
        for _, term in group:
            for i,c in enumerate(term,1):
                if not c.isascii():
                    break
                seen.add(term[:i])
        db.executemany("insert into df values(?,1) on conflict(p) do update set n=n+1", ((p,) for p in seen))
    for prefix,n in db.execute("select p,n from df"):
        yield "prefix-df",prefix,n
    skip = "('module','package','file','import','local','param','generic_param','closure','builtin')"
    for key,sym,repo in db.execute("select id,name,repo_prefix from nodes where kind not in " + skip):
        yield "exact", [repo,sym,key], key
    # Focus includes an intentionally graph-only declaration. The product and
    # native fixture tested here have matched search inputs, NOT matched graphs.
    if focus:
        return
    for tag,sql in [
        ("nodes","select count(*) from nodes"), ("edges","select count(*) from edges"),
        ("node kind","select kind,count(*) from nodes group by kind"), ("edge kind","select kind,count(*) from edges group by kind"),
        ("repo", "select repo_prefix,count(*) from nodes group by repo_prefix"),
        ("repo kind", "select repo_prefix,kind,count(*) from nodes group by repo_prefix,kind"),
        ("language", "select language,count(*) from nodes where language<>'' group by language"),
        ("repo language", "select repo_prefix,language,count(*) from nodes where language<>'' group by repo_prefix,language"),
        ("repo edges", "select coalesce(n.repo_prefix,''),count(*) from edges e left join nodes n on n.id=e.from_id group by coalesce(n.repo_prefix,'')"),
    ]:
        for *args, n in db.execute(sql):
            if n:
                yield "counter", [tag,*args], n
    for direction,key,kind,n in db.execute("select direction,node_id,kind,n from w3_adjacency"):
        yield "counter", [direction+" kind",key,kind], n
    for direction,key,n in db.execute("select direction,node_id,sum(n) from w3_adjacency group by direction,node_id"):
        yield "counter", [direction+" total",key], n


def export(kind,arm,output,focus):
    with output.open("x") as out:
        def write(rows):
            for family,key,val in rows:
                if not (focus and family == "counter"):
                    print(json.dumps([family,key,val],separators=(",",":")),file=out)
        if kind == "product":
            write(product(arm))
        else:
            path = (arm / "projected.sqlite").resolve(strict=True)
            for suffix in ("-wal","-journal"):
                side = Path(str(path)+suffix)
                if side.exists() and side.stat().st_size:
                    raise ValueError("unsealed SQLite source")
            with closing(sqlite3.connect(path.as_uri()+"?mode=ro&immutable=1",uri=True)) as db:
                db.execute("pragma temp_store=file")
                write(native(db,focus))


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("arm", choices=("native","product"))
    cli.add_argument("directory",type=Path)
    cli.add_argument("output",type=Path)
    cli.add_argument("--search-only-fixture",action="store_true")
    args = cli.parse_args()
    export(args.arm,args.directory,args.output,args.search_only_fixture)
