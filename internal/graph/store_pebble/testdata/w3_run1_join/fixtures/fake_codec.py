#!/usr/bin/env python3
"""Fixture-only stand-in to exercise process/receipt join on a Mac without Go."""
import json, gzip, sys
from collections import Counter
from pathlib import Path

def rows(d):
    p = Path(d["path"])
    raw = p.read_bytes()
    if p.suffix == ".gz": raw = gzip.decompress(raw)
    return [json.loads(x) for x in raw.splitlines()]

def count(d): return Counter(r[0] for r in rows(d))
args=dict(x[1:].split("=",1) for x in sys.argv[1:] if "=" in x)
selector=args["test.run"].strip("^$")
flag="w3-k3-spring-spec" if "Spring" in selector else "w3-k3-serving-spec"
spec=json.load(open(args[flag]))
if "Spring" in selector:
    q,=rows(spec["qualified_cohort"]); early=rows(spec["early_contract_ids"])[0]["ids"]
    pc=[count(spec[c]["logical"]) for c in ("after_main", "pre_framework_1")]
    batch=count(spec["contract_batches"])
    res={"status":"spring-absence-codec-only","fixture_only":True,"serving_credit":False,
         "private_nodes":[x["N"] for x in pc],"private_edges":[x["E"] for x in pc],
         "old_node_journal_rows":len(early),"origins":len(q["origins"]),"manifest_artifacts":1,
         "projected_files":0,"ordinary_prewrite_n_e_t":[batch[k] for k in ("N","E","shape")],
         "unchanged_ordinary_calls":sum(r[0]=="E" and r[2]["kind"]=="calls" for r in rows(spec["published_relations"]["logical"])),
         "spring_roles":{"config_key":0,"reads_config":0,"spring.Bean":0}}
    marker="W3_K3_SPRING_ABSENCE"; envelope={"input":spec,"result":res}
else:
    c=count(spec["logical"]); n,e=c["N"],c["E"]
    res={"checked_rows":{"N":n,"F":n,"R":n,"K":n,"M":n,"E":4*e,"C":1,"T":0,"W":1},
         "e1_e2_e3_e4_e5":[e,e,0,e,e],"exceptional_owners":0,"delegated_carried_c_rows":1,"charged_projection_bytes":100}
    marker="W3_K3_SERVING_PROJECTION"; envelope={"input":spec,"result":res,"status":"ordinary-serving-codec-only","serving_credit":False}
print(marker,json.dumps(envelope))
print("--- PASS: "+selector+" (0.01s)")
print("PASS")
