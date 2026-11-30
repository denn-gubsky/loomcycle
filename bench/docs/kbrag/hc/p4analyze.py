"""Score the RFC HC P4 study (PREREG-HC Amendment 4): kb/walker against kb/search on the
questions the first call escalated.

    python3 -I bench/docs/kbrag/hc/p4analyze.py --out <work>/p4   -> <out>/p4_summary.json, <out>/p4_summary.md

ConditionalQA: the 43 questions of hcconfig.P4_QIDS, P4_REPS runs per arm. A question's score is
its mean condensed F1 over the arm's runs; the difference is p4-walker - p4-search per question,
with a paired bootstrap 95% CI and two-sided p (10,000 resamples, seed 1), reported. The rule is
the RFC's (§2.8, §6.5, owner ruling): kb/search is retired when the walker's mean is at least the
search's (difference >= 0) AND the walker costs no more per question; otherwise kb/search stays
the escalation step. The rule needs both arms complete (every question, every run, ok and
condensed) and the shared checks passed: check 2 (annotated), check 9 (each question's runs of
both arms on one release, Amendment 3) and no spend stop, provider violation or state change.

p7: the escalated p7 questions (P4_P7_QIDS) with document gold, mean cited-document F1 per arm,
reported apart, never part of the rule.
"""
import argparse, json, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(1, os.path.dirname(HERE))
import hcanalyze, hcconfig, p3analyze  # noqa: E402
import common  # noqa: E402

ARMS = hcconfig.P4_ARMS
SEARCH, WALKER = ARMS


def question_scores(data, L, arm, qids, reps):
    """{qid: mean condensed F1 over reps} for the questions with all reps ok and condensed, the
    rows behind them, and the questions short of a run."""
    per, rows, short = {}, [], []
    for q in qids:
        f = []
        for rep in range(reps):
            r = L["runs"][arm].get((q, rep))
            c = L["condensed"][arm].get((q, rep, r["attempt"])) if r and r["status"] == "ok" else None
            if c:
                f.append(common.score(c["condensed"], data.qs[q]["answers"])[1])
                rows.append(r)
        if len(f) == reps:
            per[q] = sum(f) / reps
        else:
            short.append(q)
    return per, rows, short


def arm_measures(data, L, arm, qids, reps):
    per, rows, short = question_scores(data, L, arm, qids, reps)
    routes = {}
    for r in rows:
        routes[r.get("route") or "(none)"] = routes.get(r.get("route") or "(none)", 0) + 1
    return per, {"questions_complete": len(per), "short": short[:20], "runs_scored": len(rows),
                 "F1": hcanalyze.mean(per.values()),
                 "cited_page_recall": hcanalyze.mean(float(hcanalyze.cited_page(data, r)) for r in rows),
                 "usd_per_question": hcanalyze.mean(r.get("usd") for r in rows),
                 "wall_s": hcanalyze.mean(r.get("wall_s") for r in rows), "routes": routes}


def analyze(work, out, cqa_data, p7_qs, qids=hcconfig.P4_QIDS, reps=hcconfig.P4_REPS):
    C, P = p3analyze.load(out, "cqa", ARMS), p3analyze.load(out, "p7", ARMS)
    res = {"arms": {}, "checks": {}, "questions": len(qids)}
    ch = res["checks"]
    ch["2_coverage_cqa"] = p3analyze.check_coverage(work, "cqa")
    ch["9_one_release_cqa"], _ = p3analyze.one_release(C, list(qids), ARMS)
    ch["problems"] = hcanalyze.problems_of(C)
    per = {}
    for a in ARMS:
        per[a], res["arms"][a] = arm_measures(cqa_data, C, a, qids, reps)
    p7q = {q: p7_qs[q] for q in hcconfig.P4_P7_QIDS if q in p7_qs}
    res["p7"] = {}
    for a in ARMS:
        f1, n, usd = hcanalyze.p7_scores(p7q, P, a)
        res["p7"][a] = {"questions": len(f1), "runs": sum(n.values()), "F1": hcanalyze.mean(f1.values()),
                        "usd_per_run": usd}
    complete = all(len(per[a]) == len(qids) for a in ARMS)
    shared = (ch["2_coverage_cqa"]["status"] == "pass" and ch["9_one_release_cqa"]["status"] == "pass"
              and not ch["problems"])
    t = {"complete": complete}
    why = []
    if complete:
        d = [per[WALKER][q] - per[SEARCH][q] for q in qids]
        t.update(p3analyze.boot_test(d, 0.05))
        t.update(n=len(d), wins=sum(1 for v in d if v > 0), losses=sum(1 for v in d if v < 0))
        cs, cw = res["arms"][SEARCH]["usd_per_question"], res["arms"][WALKER]["usd_per_question"]
        t["score_holds"] = sum(d) / len(d) >= 0
        t["cost_holds"] = cs is not None and cw is not None and cw <= cs
        if not t["score_holds"]:
            why.append("the walker scores below kb/search")
        if not t["cost_holds"]:
            why.append("the walker costs more per question")
    else:
        why.append("a set is incomplete")
    if not shared:
        why.append("a shared check failed, or a spend stop, provider violation or state change")
    t["retire_kb_search"] = not why
    t["why_not"] = why
    res["test"] = t
    return res


def markdown(s):
    out = ["# RFC HC P4: kb/walker against kb/search on the escalated questions (Amendment 4)", ""]
    out.append("| arm | questions | CQA F1 (mean of %d runs) | cited-page recall | USD/q | wall s | p7 F1 | p7 USD/run |"
               % hcconfig.P4_REPS)
    out.append("|---|---|---|---|---|---|---|---|")
    for a, m in s["arms"].items():
        p = s["p7"][a]
        out.append("| %s | %s | %s | %s | %s | %s | %s | %s |" % (a, m["questions_complete"], m["F1"], m["cited_page_recall"],
                   m["usd_per_question"], m["wall_s"], p["F1"], p["usd_per_run"]))
    t = s["test"]
    out += ["", "| walker - search | 95% CI | p | wins / losses | retire kb/search |", "|---|---|---|---|---|",
            "| %s | %s | %s | %s / %s | %s |" % (t.get("diff"), t.get("ci"), t.get("p"), t.get("wins"), t.get("losses"),
                                             "yes" if t["retire_kb_search"] else "no: " + "; ".join(t["why_not"]))]
    out += ["", "Routes: " + json.dumps({a: m["routes"] for a, m in s["arms"].items()}),
            "", "Checks: " + json.dumps({k: (v.get("status") if isinstance(v, dict) else len(v))
                                         for k, v in s["checks"].items()})]
    return "\n".join(out) + "\n"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    import hcarms
    work = hcconfig.work()
    s = analyze(work, a.out, hcarms.load_set("cqa", work).cqa, hcarms.load_set("p7", work).qs)
    common.jdump(s, os.path.join(a.out, "p4_summary.json"), indent=2, default=list)
    md = markdown(s)
    with open(os.path.join(a.out, "p4_summary.md"), "w", encoding="utf-8") as f:
        f.write(md)
    print(md)


if __name__ == "__main__":
    main()
