"""Create the RFC HC P3 arms' tenant-side copies on both tenants (PREREG-HC Amendment 2).

    python3 -I bench/docs/kbrag/hc/p3copies.py --kb-yaml <bundle loomcycle.yaml>            # dry run
    python3 -I bench/docs/kbrag/hc/p3copies.py --kb-yaml <bundle loomcycle.yaml> --apply

Per arm of hcconfig.P3_ARMS, on each tenant:
  kbhc/answer-<arm>  the bundle's kb/answer (the server's static definition) with the code of
                     --kb-yaml's kb/answer, its CONFIG and memory_rerank set as P3_COPY says, and
                     its kb/rewrite spawn pointed at kbhc/rewrite-p3;
  kbhc/ask-<arm>     the server's kb/ask with its kb/answer spawn pointed at kbhc/answer-<arm>.
Plus kbhc/rewrite-p3: --kb-yaml's kb/rewrite prompt on the server's kb/read definition (the same
tool-less, one-iteration, temperature-0 shape), pinned to Haiku like every model agent of the study.

Idempotent: a copy whose active def already holds the wanted content is left alone, else it is
forked (or created). Prints each def's content_sha256 for the amendment. Writes only AgentDefs
under kbhc/.
"""
import argparse, os, re, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import client, hcconfig, tenant_state  # noqa: E402

PIN = {"provider": hcconfig.HAIKU[0], "model": hcconfig.HAIKU[1]}
META = {"def_id", "version", "parent_def_id", "created_at", "created_by", "created_by_agent_id",
        "created_by_run_id", "bootstrapped_from_static", "content_sha256", "name", "tenant_id",
        "retired", "active", "description", "shared", "created_by_subject", "active_def_id",
        "system_prompt_base", "tier"}
ASK_SPAWN = 'spawnArgs("kb/answer", ANSWER,'
REWRITE_SPAWN = 'name: "kb/rewrite",'
CONFIG_LINE = re.compile(r"^(\s*var CONFIG = \{)([^}]*)(\};\s*)$", re.M)


class CopyError(Exception):
    pass


def bundle_agents(path):
    import yaml  # PyYAML: the bundle is plain YAML (no custom tags in the agents block)
    with open(path, encoding="utf-8") as f:
        return yaml.safe_load(f)["agents"]


def js(v):
    return "true" if v is True else "false" if v is False else str(int(v))


def set_config(code, changes):
    """kb/answer's code with the named CONFIG keys set. Every key must already be in CONFIG, so a
    copy can never add a switch the code does not read."""
    m = CONFIG_LINE.search(code)
    if not m or len(CONFIG_LINE.findall(code)) != 1:
        raise CopyError("kb/answer's code has no single `var CONFIG = {...};` line")
    body = m.group(2)
    for k, v in sorted(changes.items()):
        rx = re.compile(r"(\b%s\s*:\s*)(true|false|\d+)" % re.escape(k))
        if len(rx.findall(body)) != 1:
            raise CopyError("CONFIG has no single %s" % k)
        body = rx.sub(lambda mm: mm.group(1) + js(v), body)
    return code[:m.start(2)] + body + code[m.end(2):]


def clean(d):
    return {k: v for k, v in d.items() if k not in META and v is not None}


def overlays(lib, kb):
    """{name: overlay} for every copy, built from the server's static definitions and --kb-yaml."""
    answer_code = kb["kb/answer"]["code"]
    if answer_code.count(REWRITE_SPAWN) != 1:
        raise CopyError("--kb-yaml's kb/answer does not spawn kb/rewrite exactly once (not the P3d code?)")
    ask = clean(lib["kb/ask"]["static_definition"])
    if ask["code_body"].count(ASK_SPAWN) != 1:
        raise CopyError("the server's kb/ask does not spawn kb/answer exactly once as %r" % ASK_SPAWN)
    answer = clean(lib["kb/answer"]["static_definition"])
    out = {}
    for arm in hcconfig.P3_ARMS:
        spec = hcconfig.P3_COPY[arm]
        a = dict(answer)
        a["code_body"] = set_config(answer_code, spec.get("config", {})).replace(
            REWRITE_SPAWN, 'name: "%s",' % hcconfig.P3_REWRITE_AGENT)
        if spec.get("rerank"):
            a["memory_rerank"] = dict(a.get("memory_rerank") or {}, **spec["rerank"])
        out[hcconfig.P3_ANSWER_AGENT[arm]] = a
        k = dict(ask)
        k["code_body"] = ask["code_body"].replace(ASK_SPAWN, 'spawnArgs("%s", ANSWER,' % hcconfig.P3_ANSWER_AGENT[arm])
        out[hcconfig.AGENTS[arm]] = k
    rw = clean(lib["kb/read"]["static_definition"])
    rw["system_prompt"] = kb["kb/rewrite"]["system_prompt"]
    rw.update(PIN)
    out[hcconfig.P3_REWRITE_AGENT] = rw
    return out


def apply_one(lc, lib, name, ov, apply, description="kb P3 study arm copy (tenant-side, not shipped)"):
    act = (lib.get(name) or {}).get("active_def_id")
    if act:
        row = lc.agentdef("get", def_id=act)
        b = tenant_state._body(row)
        if all(b.get(k) == v for k, v in ov.items()):
            return "ok", act, row.get("content_sha256")
    if not apply:
        return ("would fork" if act else "would create"), act, None
    r = lc.agentdef("fork" if act else "create", name=name, overlay=ov, promote=True,
                    description=description)
    did = r.get("def_id")
    row = lc.agentdef("get", def_id=did)
    b = tenant_state._body(row)
    bad = sorted(k for k, v in ov.items() if b.get(k) != v)
    return ("MISMATCH " + ",".join(bad)) if bad else "verified", did, row.get("content_sha256")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--kb-yaml", required=True, help="the bundle yaml whose kb/answer and kb/rewrite the copies take")
    ap.add_argument("--apply", action="store_true")
    ap.add_argument("--sets", default=",".join(hcconfig.SETS))
    a = ap.parse_args()
    kb = bundle_agents(a.kb_yaml)
    bad = 0
    for s in a.sets.split(","):
        lc = client.for_set(s)
        lc.assert_tenant()
        lib = lc.library_agents()
        for name, ov in overlays(lib, kb).items():
            what, did, sha = apply_one(lc, lib, name, ov, a.apply)
            bad += what.startswith("MISMATCH")
            print(s, name, what, did or "-", sha or "-")
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
