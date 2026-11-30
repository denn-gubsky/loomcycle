"""The P4 study (PREREG-HC Amendment 4): the copies differ only in the forced route, the arms run
with the first call off, and the retirement rule (each part of it can fail).

    python3 -I -m unittest discover -s bench/docs/kbrag/hc/tests
"""
import os, tempfile, unittest
from unittest import mock

import hcfixture
from hcfixture import FakeClient, FakeSpend, QS, write_json
import common, coverage, hcarms, hccondense, hcconfig, p3copies, p3supersede, p4analyze, p4copies, passes, tenant_state

QIDS = [q["qid"] for q in QS]
REPS = 3
ROUTE = 'var c = classify(Q.text, input.metadata);\n        var route = c.walker ? "walker" : c.overview ? "survey" : "search";\n'


class TestCopies(unittest.TestCase):
    def lib(self, code=ROUTE):
        return {"kb/ask": {"static_definition": {"provider": "code-js", "code_body": code, "tier": None}}}

    def test_each_arm_forces_its_route_and_changes_nothing_else(self):
        ov = p4copies.overlays(self.lib())
        self.assertEqual(sorted(ov), ["kbhc/ask-p4-search", "kbhc/ask-p4-walker"])
        for arm, route in hcconfig.P4_ROUTE.items():
            code = ov["kbhc/ask-" + arm]["code_body"]
            self.assertEqual(code, ROUTE.replace(p4copies.ROUTE_LINE, 'var route = "%s";' % route))
            self.assertNotIn("c.overview", code)
            self.assertNotIn("tier", ov["kbhc/ask-" + arm])

    def test_a_kb_ask_without_the_route_line_is_refused(self):
        with self.assertRaises(p3copies.CopyError):
            p4copies.overlays(self.lib("var route = pick();"))


class CostlyWalker(FakeClient):
    """The walker arm's runs spend a Haiku child; the search arm's spend nothing."""

    def tree_usage(self, run_id):
        t = FakeClient.tree_usage(self, run_id)
        if self.runs[run_id] == "kbhc/ask-p4-walker":
            t["runs"].append({"run_id": run_id + "w", "agent": "kb/walker", "provider": self.served[0],
                              "model": self.served[1], "input_tokens": 20000, "output_tokens": 500,
                              "cached_tokens": 0, "cache_creation_tokens": 0})
        return t


class P4Study:
    def __init__(self, wrong_arm="p4-search", client=FakeClient):
        self.work, self.cqa = hcfixture.make_work()
        self.out = tempfile.mkdtemp(prefix="kbrag-p4-out-")
        self.lc = client(wrong={(wrong_arm, q) for q in QIDS})
        data = hcarms.SetData("cqa", self.cqa.qs, self.cqa)
        hcarms.Runner(self.lc, data, arms=hcconfig.P4_ARMS, out=self.out, split="test", spend=FakeSpend(),
                      log=lambda s: None).run(hcarms.plan(QIDS, REPS))
        call = hccondense.hc_condense_call(self.lc, self.cqa)
        for arm in hcconfig.P4_ARMS:
            runs = passes.latest_ok_runs(arm, os.path.join(self.out, "cqa", "runs"))
            items = [((r["qid"], r["rep"], r["attempt"]), r) for _, r in sorted(runs.items())]
            passes.run_pass(self.lc, items, call, os.path.join(self.out, "cqa", "condensed", arm + ".jsonl"),
                            budget_usd=None, log=lambda s: None)
        write_json(os.path.join(self.work, "cqa", "coverage.json"),
                   dict(coverage.coverage(["D"], [{"document_id": "D", "stale": False}]), at="t"))

    def analyze(self):
        return p4analyze.analyze(self.work, self.out, self.cqa, {}, qids=QIDS, reps=REPS)


class TestRun(unittest.TestCase):
    def test_the_arms_run_their_copies_with_the_first_call_off(self):
        st = P4Study()
        bodies = [b for b in st.lc.bodies if b["agent"].startswith("kbhc/ask-p4")]
        self.assertEqual(len(bodies), len(QIDS) * REPS * 2)
        self.assertTrue(all(b["metadata"]["first_call"] is False for b in bodies))
        self.assertEqual({b["agent"] for b in bodies}, {"kbhc/ask-p4-search", "kbhc/ask-p4-walker"})

    def test_p4_keeps_its_tenant_state_apart_from_p3(self):
        with mock.patch.dict(os.environ, {hcconfig.WORK_ENV: "/w", hcconfig.STUDY_ENV: "p4"}):
            self.assertEqual(tenant_state.path("cqa"), "/w/cqa/tenant_state-p4.json")
        with mock.patch.dict(os.environ, {hcconfig.WORK_ENV: "/w", hcconfig.STUDY_ENV: "p3"}):
            self.assertEqual(tenant_state.path("cqa"), "/w/cqa/tenant_state.json")


class TestRule(unittest.TestCase):
    def test_retires_kb_search_when_the_walker_scores_as_well_at_no_more_cost(self):
        s = P4Study(wrong_arm="p4-search").analyze()
        t = s["test"]
        self.assertTrue(t["retire_kb_search"], t)
        self.assertEqual(t["diff"], 1.0)
        self.assertEqual(t["n"], len(QIDS))
        self.assertIn("retire kb/search", p4analyze.markdown(s))

    def test_keeps_kb_search_when_the_walker_scores_below_it(self):
        t = P4Study(wrong_arm="p4-walker").analyze()["test"]
        self.assertFalse(t["retire_kb_search"])
        self.assertEqual(t["why_not"], ["the walker scores below kb/search"])

    def test_keeps_kb_search_when_the_walker_costs_more(self):
        t = P4Study(wrong_arm="p4-search", client=CostlyWalker).analyze()["test"]
        self.assertTrue(t["score_holds"])
        self.assertFalse(t["retire_kb_search"])
        self.assertEqual(t["why_not"], ["the walker costs more per question"])

    def test_a_missing_run_leaves_the_rule_unmet(self):
        st = P4Study(wrong_arm="p4-search")
        path = os.path.join(st.out, "cqa", "condensed", "p4-walker.jsonl")
        rows = common.read_jsonl(path)
        os.remove(path)
        for r in rows[1:]:
            common.append_jsonl(path, r)
        s = st.analyze()
        self.assertEqual(s["arms"]["p4-walker"]["questions_complete"], len(QIDS) - 1)
        self.assertFalse(s["test"]["retire_kb_search"])
        self.assertIn("a set is incomplete", s["test"]["why_not"])

    def test_a_question_split_across_releases_leaves_the_rule_unmet(self):
        st = P4Study(wrong_arm="p4-search")
        path = os.path.join(st.out, "cqa", "runs", "p4-walker.jsonl")
        rows = common.read_jsonl(path)
        os.remove(path)
        for r in rows:
            if r["qid"] == QIDS[0]:
                r["release"] = "9.9.9@other"
            common.append_jsonl(path, r)
        s = st.analyze()
        self.assertEqual(s["checks"]["9_one_release_cqa"]["status"], "fail")
        self.assertFalse(s["test"]["retire_kb_search"])


class TestSupersede(unittest.TestCase):
    def test_a_question_short_of_a_p4_arm_is_unfinished(self):
        row = lambda arm, q, rep: {"arm": arm, "qid": q, "rep": rep, "attempt": 1, "status": "ok",  # noqa: E731
                                   "release": "R1", "ts": "t"}
        rows = {a: [row(a, q, r) for q in ("a", "b") for r in range(REPS)] for a in hcconfig.P4_ARMS}
        rows["p4-walker"] = [r for r in rows["p4-walker"] if not (r["qid"] == "b" and r["rep"] == 2)]
        self.assertEqual(p3supersede.unfinished(rows, [], REPS, arms=hcconfig.P4_ARMS), ["b"])


if __name__ == "__main__":
    unittest.main()
