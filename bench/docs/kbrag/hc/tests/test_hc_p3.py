"""The P3 study (PREREG-HC Amendment 2): the arm copies change only what P3_COPY names, the
Holm-corrected secondary tests, and the adoption rule (each part of it can fail).

    python3 -I -m unittest discover -s bench/docs/kbrag/hc/tests
"""
import os, tempfile, unittest
from unittest import mock

import hcfixture
from hcfixture import FakeClient, FakeSpend, QS, write_json
import common, coverage, hcarms, hccondense, hcconfig, p3analyze, p3copies, p3supersede, passes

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
                        "release": "1.170.0@c0ffee",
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


class TestRelease(unittest.TestCase):
    """Amendment 3: a row carries its release; check 9 holds per question."""

    def test_every_row_carries_the_release_it_ran_on(self):
        st = P3Study()
        rows = common.read_jsonl(os.path.join(st.out, "cqa", "runs", "p3-base.jsonl"))
        self.assertTrue(rows)
        self.assertEqual({r["release"] for r in rows}, {"1.170.0@c0ffee"})
        self.assertEqual(st.analyze()["checks"]["9_one_release_cqa"]["status"], "pass")

    def test_a_release_change_mid_launch_stops_the_runner(self):
        work, cqa = hcfixture.make_work()
        out = tempfile.mkdtemp(prefix="kbrag-p3-rel-")
        lc = FirstCallClient()
        calls = {"n": 0}
        real = lc.version

        def version():
            calls["n"] += 1
            v = real()
            return dict(v, version="1.171.0") if calls["n"] > 1 else v
        lc.version = version
        data = hcarms.SetData("cqa", cqa.qs, cqa)
        r = hcarms.Runner(lc, data, arms=hcconfig.P3_ARMS, out=out, split="test", spend=FakeSpend(), log=lambda s: None)
        with self.assertRaises(hcarms.Stop) as e:
            r.run(hcarms.plan(QIDS, 1))
        self.assertIn("RELEASE CHANGED", str(e.exception))

    def test_a_question_split_across_releases_fails_check_9_and_blocks_adoption(self):
        st = P3Study()
        path = os.path.join(st.out, "cqa", "runs", "p3-mq3.jsonl")
        rows = common.read_jsonl(path)
        rows[0]["release"] = "1.171.0@beef"
        os.remove(path)
        for r in rows:
            common.append_jsonl(path, r)
        s = st.analyze()
        c9 = s["checks"]["9_one_release_cqa"]
        self.assertEqual((c9["status"], c9["mixed"]), ("fail", [rows[0]["qid"]]))
        self.assertFalse(s["options"]["p3-mq3"]["adopted"])
        self.assertIn("mixed", s["options"]["p3-mq3"]["cqa"]["by_release"])

    def test_two_releases_pass_when_each_question_is_on_one(self):
        st = P3Study()
        moved = QIDS[0]
        for arm in hcconfig.P3_ARMS:
            path = os.path.join(st.out, "cqa", "runs", arm + ".jsonl")
            rows = common.read_jsonl(path)
            for r in rows:
                if r["qid"] == moved:
                    r["release"] = "1.171.0@beef"
            os.remove(path)
            for r in rows:
                common.append_jsonl(path, r)
        s = st.analyze()
        c9 = s["checks"]["9_one_release_cqa"]
        self.assertEqual(c9["status"], "pass")
        self.assertEqual(c9["questions_by_release"]["1.171.0@beef"], 1)
        self.assertEqual(s["options"]["p3-mq3"]["cqa"]["by_release"]["1.171.0@beef"]["n"], 1)
        self.assertTrue(s["options"]["p3-mq3"]["adopted"])

    def test_a_row_without_the_field_takes_its_launch_release(self):
        vs = [{"version": "1.174.0", "commit": "a", "when": "start", "ts": "2026-11-29T10:00:00Z"},
              {"error": "502", "when": "end", "ts": "2026-11-29T11:00:00Z"},
              {"version": "1.175.0", "commit": "b", "when": "start", "ts": "2026-11-29T20:00:00Z"}]
        self.assertEqual(p3analyze.release_of({"ts": "2026-11-29T10:30:00Z"}, vs), "1.174.0@a")
        self.assertEqual(p3analyze.release_of({"ts": "2026-11-29T21:00:00Z"}, vs), "1.175.0@b")
        self.assertIsNone(p3analyze.release_of({"ts": "2026-11-29T09:00:00Z"}, vs))
        self.assertEqual(p3analyze.release_of({"ts": "x", "release": "r"}, vs), "r")


class TestSupersede(unittest.TestCase):
    def write(self, d, rows):
        for r in rows:
            common.append_jsonl(os.path.join(d, r["arm"] + ".jsonl"), r)

    def row(self, arm, q, status="ok", rel="R1", attempt=1):
        return {"arm": arm, "qid": q, "rep": 0, "attempt": attempt, "status": status, "release": rel, "ts": "t"}

    def test_moves_only_the_unfinished_questions_and_keeps_their_rows(self):
        d = tempfile.mkdtemp(prefix="kbrag-p3-sup-")
        arms = hcconfig.P3_ARMS
        rows = [self.row(a, "done") for a in arms]                       # finished on R1
        rows += [self.row(a, "half") for a in arms[:3]]                  # three arms only
        rows += [self.row(a, "fail") for a in arms[1:]] + [self.row(arms[0], "fail", "failed")]
        rows += [self.row(a, "split", rel="R2" if a == arms[0] else "R1") for a in arms]
        rows += [self.row(arms[0], "retried", "failed")] + [self.row(a, "retried", attempt=2 if a == arms[0] else 1) for a in arms]
        self.write(d, rows)
        drop, n = p3supersede.supersede(d, 1, apply=False)
        self.assertEqual(drop, ["fail", "half", "split"])
        self.assertEqual(len(common.read_jsonl(os.path.join(d, arms[0] + ".jsonl"))), 6)  # dry run moved nothing
        p3supersede.supersede(d, 1, apply=True)
        left = common.read_jsonl(os.path.join(d, arms[0] + ".jsonl"))
        self.assertEqual(sorted({r["qid"] for r in left}), ["done", "retried"])
        gone = common.read_jsonl(os.path.join(d, "superseded", arms[0] + ".jsonl"))
        self.assertEqual(sorted(r["qid"] for r in gone), ["fail", "half", "split"])
        self.assertEqual(p3supersede.supersede(d, 1, apply=False)[0], [])


class TestReplay(unittest.TestCase):
    """Amendment 3 note: a re-run after superseding must not reuse an idempotency key."""

    def move_question(self, st, q):
        d = os.path.join(st.out, "cqa", "runs")
        os.makedirs(os.path.join(d, "superseded"), exist_ok=True)
        for arm in hcconfig.P3_ARMS:
            rows = common.read_jsonl(os.path.join(d, arm + ".jsonl"))
            os.remove(os.path.join(d, arm + ".jsonl"))
            for r in rows:
                common.append_jsonl(os.path.join(d, "superseded" if r["qid"] == q else "", arm + ".jsonl"), r)
        return d

    def test_a_superseded_question_runs_again_under_a_new_attempt(self):
        st = P3Study()
        q = QIDS[0]
        d = self.move_question(st, q)
        lc = FirstCallClient()
        data = hcarms.SetData("cqa", st.cqa.qs, st.cqa)
        hcarms.Runner(lc, data, arms=hcconfig.P3_ARMS, out=st.out, split="test", spend=FakeSpend(),
                      log=lambda s: None).run(hcarms.plan(QIDS, 1))
        for arm in hcconfig.P3_ARMS:
            new = [r for r in common.read_jsonl(os.path.join(d, arm + ".jsonl")) if r["qid"] == q]
            self.assertEqual([r["attempt"] for r in new], [2], arm)
        self.assertEqual(p3supersede.supersede(d, 1, apply=False)[0], [])

    def test_a_replayed_run_fails_check_9_and_is_superseded_again(self):
        st = P3Study()
        q = QIDS[0]
        d = os.path.join(st.out, "cqa", "runs")
        rows = [r for r in common.read_jsonl(os.path.join(d, "p3-base.jsonl")) if r["qid"] == q]
        common.append_jsonl(os.path.join(d, "superseded", "p3-base.jsonl"), dict(rows[0], release="1.170.0@old"))
        s = st.analyze()
        self.assertEqual(s["checks"]["9_one_release_cqa"]["status"], "fail")
        self.assertIn(q, s["checks"]["9_one_release_cqa"]["mixed"])
        self.assertEqual(p3supersede.supersede(d, 1, apply=False)[0], [q])


if __name__ == "__main__":
    unittest.main()
