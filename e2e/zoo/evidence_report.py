#!/usr/bin/env python3
"""Evidence report of the AI runs: which context documents the model was given and which it mentioned.

Reads AI run records (the JSON files of ai.runs_dir, written as <...>/<scenario>/state/ai-runs/*.json; the zoo queue
archives them under state/results/<task>/a*/c*/<scenario>/state/ai-runs/) from one or more directory trees and prints,
per scenario, every diagnosis (the documents with their lengths, the documents cited, the conclusion category), then a
table of the documents that were given but never cited and the names cited that were never given.

Matching is the platform's string matching (cited_docs): a name found counts as cited, which does not mean the
reasoning about it was right. A "cited but never given" name is a document that was not in the prompt, or a name the
model made up or wrote wrongly. Runs written before the evidence trace (no context_docs) are counted and skipped.

Usage:
  evidence_report.py ROOT [ROOT ...] [--scenario SUBSTRING] [--json]
"""
import argparse
import json
import os
import sys
from collections import defaultdict


def find_runs(root):
    """Yield (scenario, run_label, path) for every state/ai-runs/*.json under root."""
    for dirpath, dirnames, filenames in os.walk(root):
        if os.path.basename(dirpath) != "ai-runs" or os.path.basename(os.path.dirname(dirpath)) != "state":
            continue
        scen_dir = os.path.dirname(os.path.dirname(dirpath))
        scenario = os.path.basename(scen_dir)
        label = os.path.relpath(scen_dir, root)
        for fn in sorted(filenames):
            if fn.endswith(".json"):
                yield scenario, label, os.path.join(dirpath, fn)
        dirnames[:] = []


def load(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError) as e:
        print(f"skip {path}: {e}", file=sys.stderr)
        return None


def conclusion(run):
    d = run.get("diagnosis") or {}
    c = d.get("conclusion")
    if c and c.get("category"):
        return c["category"] + (" (report-only)" if d.get("report_only") else "")
    return "no conclusion"


def collect(roots, scenario_filter):
    scen = defaultdict(list)  # scenario -> list of diagnosis dicts
    untraced = 0
    for root in roots:
        for scenario, label, path in find_runs(root):
            if scenario_filter and scenario_filter not in scenario:
                continue
            run = load(path)
            if run is None:
                continue
            docs = run.get("context_docs")
            if docs is None:
                untraced += 1
                continue
            scen[scenario].append({
                "run": label,
                "file": os.path.basename(path),
                "docs": [{"name": d.get("name", "?"), "chars": d.get("chars", 0), "truncated": bool(d.get("truncated")),
                          "removed_lines": d.get("removed_lines", 0)} for d in docs],
                "labels": run.get("prompt_labels", 0),
                "cited": sorted(set(run.get("cited_docs") or [])),
                "conclusion": conclusion(run),
            })
    return scen, untraced


def summarize(diags):
    given = set(d["name"] for x in diags for d in x["docs"])
    cited = set(n for x in diags for n in x["cited"])
    return sorted(given - cited), sorted(cited - given)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("roots", nargs="+", help="result directory trees to scan")
    ap.add_argument("--scenario", default="", help="only scenarios whose name contains this")
    ap.add_argument("--json", action="store_true", help="machine-readable output")
    a = ap.parse_args()

    scen, untraced = collect(a.roots, a.scenario)
    if a.json:
        out = {}
        for s, diags in sorted(scen.items()):
            never_cited, never_given = summarize(diags)
            out[s] = {"diagnoses": diags, "given_never_cited": never_cited, "cited_never_given": never_given}
        json.dump({"scenarios": out, "runs_without_trace": untraced}, sys.stdout, indent=1, ensure_ascii=False)
        print()
        return 0

    for s, diags in sorted(scen.items()):
        print(f"== {s}  ({len(diags)} diagnoses)")
        for x in diags:
            docs = " ".join(f"{d['name']}={d['chars']}{'~' if d['truncated'] else ''}" for d in x["docs"]) or "(none)"
            print(f"  {x['run']} / {x['file']}")
            print(f"    given : {docs}  [labels={x['labels']}]")
            print(f"    cited : {', '.join(x['cited']) or '(none)'}")
            print(f"    result: {x['conclusion']}")
    print("\n== given but never cited / cited but never given (per scenario, over all its diagnoses)")
    w = max([len(s) for s in scen] + [8])
    print(f"{'scenario':<{w}}  {'n':>3}  given-never-cited  |  cited-never-given")
    for s, diags in sorted(scen.items()):
        never_cited, never_given = summarize(diags)
        print(f"{s:<{w}}  {len(diags):>3}  {', '.join(never_cited) or '-'}  |  {', '.join(never_given) or '-'}")
    print("\n(chars: ~ = the text carries a cut marker; a cited name is a name match, not proof of sound reasoning)")
    if untraced:
        print(f"{untraced} run record(s) without context_docs skipped (written before the evidence trace, or ai.evidence_trace: false)")
    if not scen and not untraced:
        print("no state/ai-runs/*.json found")
    return 0


if __name__ == "__main__":
    sys.exit(main())
