"""Set aside the rows of every P3 question not finished on one release (PREREG-HC Amendment 3).

    python3 -I bench/docs/kbrag/hc/p3supersede.py --out <work>/p3 --set cqa --reps 1            # dry run
    python3 -I bench/docs/kbrag/hc/p3supersede.py --out <work>/p3 --set cqa --reps 1 --apply

Run it with no harness running, after the server moved to a new release and before the next
launch. A question is finished when every arm (hcconfig.P3_ARMS, or --arms) holds an ok row for each of
its reps 0..reps-1 and all those rows ran on one release (p3analyze.release_of). Every row of
an unfinished question, failed attempts included, moves from runs/<arm>.jsonl to
runs/superseded/<arm>.jsonl, so the next launch runs the whole question again on one release
and check 9 can hold. Rows are copied to the superseded file before the arm file is rewritten.

A question is also unfinished when a live row holds a run a superseded row already held: the
server replayed the old run for a reused idempotency key, so the row's release is not where
the run ran (Amendment 3, note). hcarms.py now counts superseded rows in the attempt number,
so a re-run gets a new key.
"""
import argparse, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(1, os.path.dirname(HERE))
import hcconfig, p3analyze  # noqa: E402
import common  # noqa: E402


def unfinished(rows, versions, reps, old=None, arms=hcconfig.P3_ARMS):
    """rows: {arm: [row, ...]} -> the sorted qids that are not finished on one release. old:
    the superseded rows {arm: [row, ...]}; a live row holding one of their runs is a replay."""
    qids = {r["qid"] for rs in rows.values() for r in rs}
    replayed = p3analyze.replayed_qids(rows, old or {})
    out = []
    for q in sorted(qids):
        rels, done = set(), q not in replayed
        for a in arms:
            last = common.latest(r for r in rows.get(a, []) if r["qid"] == q)
            for rep in range(reps):
                r = last.get((q, rep))
                if not r or r["status"] != "ok":
                    done = False
                else:
                    rels.add(p3analyze.release_of(r, versions))
        if not done or len(rels) != 1 or None in rels:
            out.append(q)
    return out


def supersede(d, reps, apply, arms=hcconfig.P3_ARMS):
    rows = {a: common.read_jsonl(os.path.join(d, a + ".jsonl")) for a in arms}
    versions = common.read_jsonl(os.path.join(d, "versions.jsonl"))
    old = {a: common.read_jsonl(os.path.join(d, "superseded", a + ".jsonl")) for a in arms}
    drop = set(unfinished(rows, versions, reps, old, arms))
    moved = {a: [r for r in rs if r["qid"] in drop] for a, rs in rows.items()}
    if apply:
        os.makedirs(os.path.join(d, "superseded"), exist_ok=True)
        for a, rs in rows.items():
            if not moved[a]:
                continue
            for r in moved[a]:
                common.append_jsonl(os.path.join(d, "superseded", a + ".jsonl"), r)
            path = os.path.join(d, a + ".jsonl")
            tmp = path + ".tmp"
            with open(tmp, "w", encoding="utf-8"):
                pass
            for r in rs:
                if r["qid"] not in drop:
                    common.append_jsonl(tmp, r)
            os.replace(tmp, path)
    return sorted(drop), {a: len(m) for a, m in moved.items()}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("--set", required=True, choices=hcconfig.SETS)
    ap.add_argument("--reps", type=int, required=True)
    ap.add_argument("--apply", action="store_true")
    ap.add_argument("--arms", default=",".join(hcconfig.P3_ARMS), help="the study's arms (P4: p4-search,p4-walker)")
    a = ap.parse_args()
    drop, n = supersede(os.path.join(a.out, a.set, "runs"), a.reps, a.apply, tuple(a.arms.split(",")))
    print("%s %d question(s) unfinished: %s" % ("moved" if a.apply else "would move", len(drop), drop[:20]))
    print("rows per arm:", n)


if __name__ == "__main__":
    main()
