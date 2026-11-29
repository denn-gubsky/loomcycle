"""The P3 study (PREREG-HC Amendment 2): the arm copies change only what P3_COPY names, the
Holm-corrected secondary tests, and the adoption rule (each part of it can fail).

    python3 -I -m unittest discover -s bench/docs/kbrag/hc/tests
"""
import os, tempfile, unittest
from unittest import mock

import hcfixture
from hcfixture import FakeClient, FakeSpend, QS, write_json
import common, coverage, hcarms, hccondense, hcconfig, p3analyze, p3copies, passes

QIDS = [q["qid"] for q in QS]
CODE = ('function x() {\n  var a = { name: "kb/rewrite", result: "object" };\n}\n'
        '      var CONFIG = { search_limit: 20, k: 5, section_chars: 6000, context_chars: 30000, rewrites: 0, expand: false, expand_children: 8 };\n')


class TestCopies(unittest.TestCase):
    def test_set_config_changes_only_the_named_keys(self):
        got = p3copies.set_config(CODE, {"k": 10, "expand": True})
        self.assertIn("k: 10, section_chars: 6000, context_chars: 30000, rewrites: 0, expand: true, expand_children: 8", got)
        self.assertEqual(p3copies.set_config(CODE, {}), CODE)

    def test_set_config_refuses_a_switch_the_code_does_not_read(self):
        with self.assertRaises(p3copies.CopyError):
            p3copies.set_config(CODE, {"queries": 3})
        with self.assertRaises(p3copies.CopyError):
            p3copies.set_config("var x = 1;", {"k": 10})

    def lib(self):
        ask = 'var a = call(spawnArgs("kb/answer", ANSWER, "", false));'
        return {"kb/ask": {"static_definition": {"provider": "code-js", "code_body": ask, "tier": None}},
                "kb/answer": {"static_definition": {"provider": "code-js", "code_body": "OLD", "memory_rerank": {"enabled": True}}},
                "kb/read": {"static_definition": {"tools": ["-Calc"], "max_iterations": 1, "tier": "middle",
                                                  "system_prompt": "read"}}}

    def test_each_arm_gets_its_own_pair_differing_only_by_its_option(self):
        ov = p3copies.overlays(self.lib(), {"kb/answer": {"code": CODE}, "kb/rewrite": {"system_prompt": "rewrite"}})
        self.assertEqual(len(ov), 2 * len(hcconfig.P3_ARMS) + 1)
        for arm in hcconfig.P3_ARMS:
            ans, ask = ov["kbhc/answer-" + arm], ov["kbhc/ask-" + arm]
            self.assertIn('spawnArgs("kbhc/answer-%s", ANSWER' % arm, ask["code_body"])
            self.assertIn('name: "kbhc/rewrite-p3",', ans["code_body"])
            self.assertNotIn('"kb/rewrite"', ans["code_body"])
        base = ov["kbhc/answer-p3-base"]
        self.assertIn("k: 5,", base["code_body"])
        self.assertIn("rewrites: 0,", base["code_body"])
        self.assertEqual(base["memory_rerank"], {"enabled": True})
        self.assertIn("k: 20, section_chars: 6000, context_chars: 120000", ov["kbhc/answer-p3-k20"]["code_body"])
        self.assertIn("expand: true", ov["kbhc/answer-p3-expand"]["code_body"])
        self.assertIn("rewrites: 3,", ov["kbhc/answer-p3-mq3"]["code_body"])
        self.assertEqual(ov["kbhc/answer-p3-pool26"]["memory_rerank"], {"enabled": True, "candidates": 26})
        self.assertEqual(ov["kbhc/answer-p3-pool26"]["code_body"], base["code_body"])
        rw = ov["kbhc/rewrite-p3"]
        self.assertEqual((rw["provider"], rw["model"], rw["system_prompt"]), hcconfig.HAIKU + ("rewrite",))
        self.assertNotIn("tier", rw)

    def test_a_kb_answer_without_the_rewrite_spawn_is_refused(self):
        with self.assertRaises(p3copies.CopyError):
            p3copies.overlays(self.lib(), {"kb/answer": {"code": "var CONFIG = { k: 5 };"}, "kb/rewrite": {"system_prompt": "r"}})


class TestStats(unittest.TestCase):
    def test_holm_steps_down_and_stays_monotone(self):
        self.assertEqual(p3analyze.holm({"a": 0.01, "b": 0.04, "c": 0.03}), {"a": 0.03, "c": 0.06, "b": 0.06})

    def test_boot_test_p_is_small_for_a_sure_gain_and_one_for_none(self):
        self.assertEqual(p3analyze.boot_test([1.0] * 20, 0.05)["p"], 1.0 / hcconfig.BOOT_N)
        self.assertEqual(p3analyze.boot_test([0.0] * 20, 0.05)["p"], 1.0)


class FirstCallClient(FakeClient):
    """A P3 arm's kb/ask copy always takes the first call."""

    def run(self, agent, prompt=None, **kw):
        if agent.startswith("kbhc/ask-p3"):
            kw["metadata"] = dict(kw.get("metadata") or {}, first_call=True)
        return FakeClient.run(self, agent, prompt, **kw)


GUARD = ("g1", "g2")
P7_QS = {q: {"gold": ["D-" + q], "also": [], "gold_topics": []} for q in GUARD}


class P3Study:
    """ConditionalQA: p3-base wrong on every question; p3-k10 wrong too (no gain); the other
    options right everywhere. p7 guard: hand-written rows, p3-k20 cites the wrong document."""

    def __init__(self, reranked=None, guard_wrong=("p3-k20",)):
        self.work, self.cqa = hcfixture.make_work()
        self.out = tempfile.mkdtemp(prefix="kbrag-p3-out-")
        wrong = {(a, q) for a in ("p3-base", "p3-k10") for q in QIDS}
        lc = FirstCallClient(wrong=wrong, reranked=reranked)
        data = hcarms.SetData("cqa", self.cqa.qs, self.cqa)
        hcarms.Runner(lc, data, arms=hcconfig.P3_ARMS, out=self.out, split="test", spend=FakeSpend(),
                      log=lambda s: None).run(hcarms.plan(QIDS, 1))
        call = hccondense.hc_condense_call(lc, self.cqa)
        for arm in hcconfig.P3_ARMS:
            runs = passes.latest_ok_runs(arm, os.path.join(self.out, "cqa", "runs"))
            items = [((r["qid"], r["rep"], r["attempt"]), r) for _, r in sorted(runs.items())]
            passes.run_pass(lc, items, call, os.path.join(self.out, "cqa", "condensed", arm + ".jsonl"),
                            budget_usd=None, log=lambda s: None)
        for s in ("cqa", "p7"):
            write_json(os.path.join(self.work, s, "coverage.json"), dict(coverage.coverage(["D"], [{"document_id": "D", "stale": False}]), at="t"))
        d = os.path.join(self.out, "p7", "runs")
        os.makedirs(d, exist_ok=True)
        common.append_jsonl(os.path.join(d, "versions.jsonl"), {"version": "1.170.0", "commit": "c0ffee"})
        for arm in hcconfig.P3_ARMS:
            for q in GUARD:
                for rep in range(hcconfig.P7_REPS):
                    doc = "D-other" if arm in guard_wrong else "D-" + q
                    common.append_jsonl(os.path.join(d, arm + ".jsonl"), {
                        "arm": arm, "qid": q, "rep": rep, "attempt": 1, "status": "ok", "state": "s",
                        "citations": {"docs": [doc], "chunks": []}, "chunk_docs": {}, "usd": 0.01})

    def analyze(self):
        with mock.patch.object(hcconfig, "P3_GUARD_QIDS", GUARD):
            return p3analyze.analyze(self.work, self.out, self.cqa, QIDS, P7_QS)


class TestAnalyze(unittest.TestCase):
    def test_adopts_only_an_option_that_gains_holds_its_guard_and_is_reranked(self):
        s = P3Study().analyze()
        o = s["options"]
        for name in ("p3-pool26", "p3-expand", "p3-mq3"):
            self.assertTrue(o[name]["adopted"], (name, o[name]))
            self.assertEqual(o[name]["cqa"]["diff"], 1.0)
        self.assertFalse(o["p3-k10"]["adopted"])
        self.assertIn("ConditionalQA gain not shown", o["p3-k10"]["why_not"])
        self.assertFalse(o["p3-k20"]["adopted"])
        self.assertEqual(o["p3-k20"]["p7_guard"]["diff"], -1.0)
        self.assertEqual(o["p3-k20"]["why_not"], ["p7 guard lost more than 0.02"])
        self.assertIn("p3-mq3", p3analyze.markdown(s))

    def test_an_unreranked_first_call_blocks_adoption(self):
        s = P3Study(reranked=lambda qid: False).analyze()
        self.assertEqual(s["arms"]["p3-mq3"]["check_3_reranked"]["status"], "fail")
        self.assertFalse(s["options"]["p3-mq3"]["adopted"])
        self.assertIn("check 3 (reranked) not passed", s["options"]["p3-mq3"]["why_not"])

    def test_a_missing_condensed_row_leaves_the_option_untested(self):
        st = P3Study()
        path = os.path.join(st.out, "cqa", "condensed", "p3-expand.jsonl")
        rows = common.read_jsonl(path)
        os.remove(path)
        for r in rows[1:]:
            common.append_jsonl(path, r)
        s = st.analyze()
        self.assertFalse(s["options"]["p3-expand"]["cqa_complete"])
        self.assertIn("ConditionalQA set incomplete", s["options"]["p3-expand"]["why_not"])


if __name__ == "__main__":
    unittest.main()
