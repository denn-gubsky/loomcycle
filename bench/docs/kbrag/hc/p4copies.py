"""Create the RFC HC P4 arms' tenant-side copies of kb/ask on both tenants (PREREG-HC Amendment 4).

    python3 -I bench/docs/kbrag/hc/p4copies.py            # dry run
    python3 -I bench/docs/kbrag/hc/p4copies.py --apply

Per arm of hcconfig.P4_ARMS, on each tenant: kbhc/ask-<arm>, the server's kb/ask with its route
line fixed to hcconfig.P4_ROUTE[arm] ("search" or "walker"). Everything else is the server's
kb/ask: the classifier still runs (its result only feeds the search path's partial-coverage rule,
as today), the arms run with first_call: false, and the search arm goes on to kb/walker on
partial coverage exactly as an escalated question does. Idempotent; prints each def's
content_sha256 for the amendment. Writes only AgentDefs under kbhc/.
"""
import argparse, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import client, hcconfig  # noqa: E402
from p3copies import CopyError, apply_one, clean  # noqa: E402

ROUTE_LINE = 'var route = c.walker ? "walker" : c.overview ? "survey" : "search";'


def overlays(lib):
    """{name: overlay} for every P4 copy, built from the server's static kb/ask."""
    ask = clean(lib["kb/ask"]["static_definition"])
    if ask["code_body"].count(ROUTE_LINE) != 1:
        raise CopyError("the server's kb/ask does not hold the route line exactly once: %r" % ROUTE_LINE)
    out = {}
    for arm in hcconfig.P4_ARMS:
        k = dict(ask)
        k["code_body"] = ask["code_body"].replace(ROUTE_LINE, 'var route = "%s";' % hcconfig.P4_ROUTE[arm])
        out[hcconfig.AGENTS[arm]] = k
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--apply", action="store_true")
    ap.add_argument("--sets", default=",".join(hcconfig.SETS))
    a = ap.parse_args()
    bad = 0
    for s in a.sets.split(","):
        lc = client.for_set(s)
        lc.assert_tenant()
        lib = lc.library_agents()
        for name, ov in overlays(lib).items():
            what, did, sha = apply_one(lc, lib, name, ov, a.apply, "kb P4 study arm copy (tenant-side, not shipped)")
            bad += what.startswith("MISMATCH")
            print(s, name, what, did or "-", sha or "-")
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
