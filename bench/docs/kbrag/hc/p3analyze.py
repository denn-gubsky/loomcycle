"""Score the RFC HC P3 study (PREREG-HC Amendment 2): each search option against p3-base.

    python3 -I bench/docs/kbrag/hc/p3analyze.py --out <work>/p3   -> <out>/p3_summary.json, <out>/p3_summary.md

Per option (hcconfig.P3_OPTIONS): the ConditionalQA test (rep 0 of the 800, condensed F1,
option - p3-base, paired bootstrap over questions, 10,000 resamples, seed 1, two-sided p from the
bootstrap distribution, Holm across the options at family alpha 0.05) and the p7 guard (the guard
questions with document gold, three runs each, mean cited-document F1 per question, option -
p3-base, point estimate against P3_GUARD_BOUND). An option is adopted only when its test holds
(Holm-adjusted p < alpha, mean > 0), its guard holds, the arm passes check 3, and both sets are
complete for it. Cost is reported beside each, never a gate.
"""
import argparse, json, os, random, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(1, os.path.dirname(HERE))
import hcanalyze, hcconfig  # noqa: E402
import common  # noqa: E402

ARMS = hcconfig.P3_ARMS
BASE = "p3-base"


def load(out, set_name):
    d = os.path.join(out, set_name)
    rd = lambda sub, arm: common.read_jsonl(os.path.join(d, sub, arm + ".jsonl"))  # noqa: E731
    return {"runs": {a: common.latest(rd("runs", a)) for a in ARMS},
            "condensed": {a: {(r["qid"], r["rep"], r["attempt"]): r for r in rd("condensed", a) if r["status"] == "ok"}
                          for a in ARMS},
            "versions": common.read_jsonl(os.path.join(d, "runs", "versions.jsonl")),
            "events": common.read_jsonl(os.path.join(d, "runs", "events.jsonl"))}


def boot(diffs, n=hcconfig.BOOT_N, seed=hcconfig.BOOT_SEED):
    """Sorted bootstrap means of paired differences (../analyze.bootstrap_ci's resampling)."""
    rng = random.Random(seed)
    m = len(diffs)
    return sorted(sum(rng.choices(diffs, k=m)) / m for _ in range(n))


def boot_test(diffs, alpha):
    """Mean, the (1 - alpha) percentile CI, and a two-sided p: twice the smaller tail share of the
    bootstrap means at or beyond 0, at least 1/n."""
    means = boot(diffs)
    n = len(means)
    lo, hi = means[int(alpha / 2 * n)], means[int((1 - alpha / 2) * n) - 1]
    tail = min(sum(1 for x in means if x <= 0), sum(1 for x in means if x >= 0)) / n
    return {"diff": round(sum(diffs) / len(diffs), 4), "ci": [round(lo, 4), round(hi, 4)],
            "p": max(1.0 / n, min(1.0, 2 * tail))}


def holm(ps):
    """{name: p} -> {name: Holm-adjusted p} (step-down, monotone, capped at 1)."""
    order = sorted(ps, key=lambda k: ps[k])
    out, run, m = {}, 0.0, len(order)
    for i, k in enumerate(order):
        run = max(run, min(1.0, (m - i) * ps[k]))
        out[k] = round(run, 6)
    return out


def reranked_share(rows):
    ran = [r for r in rows.values() if r["status"] == "ok" and r.get("first_call_ran")]
    if not ran:
        return None, 0
    return round(sum(1 for r in ran if r.get("reranked") is True) / len(ran), 4), len(ran)


def check_coverage(work, set_name):
    cov = hcanalyze.jload(os.path.join(work, set_name, "coverage.json")) or {}
    c2 = cov.get("check_2") or cov
    return {"status": c2.get("status", "not-run"), "coverage": c2.get("coverage"), "stale_share": c2.get("stale_share")}


def one_release(L):
    vs = {(v.get("version"), v.get("commit")) for v in L["versions"]}
    return {"status": "pass" if len(vs) == 1 else ("not-run" if not vs else "fail"), "versions": sorted(map(list, vs))}


def analyze(work, out, cqa_data, test_qids, p7_qs):
    C, P = load(out, "cqa"), load(out, "p7")
    guard_q = sorted(q for q in hcconfig.P3_GUARD_QIDS if q in p7_qs and p7_qs[q]["gold"] and not p7_qs[q]["gold_topics"])
    res = {"arms": {}, "options": {}, "checks": {}, "guard_questions": guard_q}
    ch = res["checks"]
    ch["2_coverage_cqa"], ch["2_coverage_p7"] = check_coverage(work, "cqa"), check_coverage(work, "p7")
    ch["9_one_release_cqa"], ch["9_one_release_p7"] = one_release(C), one_release(P)
    ch["problems"] = hcanalyze.problems_of(C) + hcanalyze.problems_of(P)
    sc, f1, nruns = {}, {}, {}
    for a in ARMS:
        m, s, rows = hcanalyze.cqa_arm_measures(cqa_data, C, a, test_qids)
        f1[a], nruns[a], usd = hcanalyze.p7_scores({q: p7_qs[q] for q in guard_q}, P, a)
        share, n = reranked_share(C["runs"][a])
        res["arms"][a] = {"cqa": m, "p7_guard": {"questions": len(f1[a]), "F1": hcanalyze.mean(f1[a].values()),
                                                  "usd_per_run": usd},
                          "check_3_reranked": {"share": share, "first_call_rows": n,
                                               "status": "not-run" if share is None else
                                               ("pass" if share >= hcconfig.RERANKED_MIN else "fail")}}
        sc[a] = {q: v[1] for q, v in s.items()}
    shared = ch["2_coverage_cqa"]["status"] == "pass" and ch["9_one_release_cqa"]["status"] == "pass" and not ch["problems"]
    shared_p7 = ch["2_coverage_p7"]["status"] == "pass" and ch["9_one_release_p7"]["status"] == "pass"
    base_full = len(sc[BASE]) == len(test_qids)
    ps = {}
    for o in hcconfig.P3_OPTIONS:
        x = {"cost_usd_per_question": {"option": res["arms"][o]["cqa"]["usd_per_question"],
                                       "base": res["arms"][BASE]["cqa"]["usd_per_question"]}}
        complete = base_full and len(sc[o]) == len(test_qids)
        x["cqa_complete"] = complete
        if complete:
            d = [sc[o][q] - sc[BASE][q] for q in test_qids]
            x["cqa"] = boot_test(d, hcconfig.P3_ALPHA)
            x["cqa"].update(n=len(d), wins=sum(1 for v in d if v > 0), losses=sum(1 for v in d if v < 0))
            ps[o] = x["cqa"]["p"]
        g_complete = all(nruns[a].get(q) == hcconfig.P7_REPS for a in (o, BASE) for q in guard_q)
        x["p7_guard_complete"] = g_complete
        if g_complete and guard_q:
            d = [f1[o][q] - f1[BASE][q] for q in guard_q]
            x["p7_guard"] = {"n": len(d), "diff": round(sum(d) / len(d), 4), "bound": hcconfig.P3_GUARD_BOUND,
                             "holds": sum(d) / len(d) >= hcconfig.P3_GUARD_BOUND}
        res["options"][o] = x
    adj = holm(ps)
    for o, x in res["options"].items():
        why = []
        if o in adj:
            x["cqa"]["p_holm"] = adj[o]
            x["cqa"]["holds"] = adj[o] < hcconfig.P3_ALPHA and x["cqa"]["diff"] > 0
            if not x["cqa"]["holds"]:
                why.append("ConditionalQA gain not shown")
        else:
            why.append("ConditionalQA set incomplete")
        if "p7_guard" not in x:
            why.append("p7 guard incomplete")
        elif not x["p7_guard"]["holds"]:
            why.append("p7 guard lost more than %.2f" % -hcconfig.P3_GUARD_BOUND)
        if res["arms"][o]["check_3_reranked"]["status"] != "pass":
            why.append("check 3 (reranked) not passed")
        if not shared:
            why.append("a shared check failed, or a spend stop, provider violation or state change")
        if not shared_p7:
            why.append("a shared p7 check failed")
        x["adopted"] = not why
        x["why_not"] = why
    return res


def markdown(s):
    out = ["# RFC HC P3: search options against p3-base (Amendment 2)", ""]
    out.append("| arm | CQA F1 | span | yes/no | USD/q | reranked | p7 guard F1 | USD/run |")
    out.append("|---|---|---|---|---|---|---|---|")
    for a, m in s["arms"].items():
        c, g = m["cqa"], m["p7_guard"]
        out.append("| %s | %s | %s | %s | %s | %s | %s | %s |" % (a, c["F1"], c.get("F1_span"), c.get("F1_yes_no"),
                   c["usd_per_question"], m["check_3_reranked"]["share"], g["F1"], g["usd_per_run"]))
    out += ["", "| option | CQA diff | 95% CI | p | p (Holm) | p7 guard diff | adopted |", "|---|---|---|---|---|---|---|"]
    for o, x in s["options"].items():
        c, g = x.get("cqa") or {}, x.get("p7_guard") or {}
        out.append("| %s | %s | %s | %s | %s | %s | %s |" % (o, c.get("diff"), c.get("ci"), c.get("p"), c.get("p_holm"),
                   g.get("diff"), "yes" if x["adopted"] else "no: " + "; ".join(x["why_not"])))
    out += ["", "Checks: " + json.dumps({k: (v.get("status") if isinstance(v, dict) else len(v)) for k, v in s["checks"].items()})]
    return "\n".join(out) + "\n"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    import hcarms, splits
    work = hcconfig.work()
    s = analyze(work, a.out, hcarms.load_set("cqa", work).cqa, splits.load()["test"], hcarms.load_set("p7", work).qs)
    common.jdump(s, os.path.join(a.out, "p3_summary.json"), indent=2, default=list)
    md = markdown(s)
    with open(os.path.join(a.out, "p3_summary.md"), "w", encoding="utf-8") as f:
        f.write(md)
    print(md)


if __name__ == "__main__":
    main()
