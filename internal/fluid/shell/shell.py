#!/usr/bin/env python3
# The FluidUI shell's server half (RFC HM §3): a surface's page.
#
# The Surface tool writes this file into the workspace and starts it as one
# of the workspace's servers:
#
#   python3 .fluid/shell.py --port 8790
#
# It talks to the agent only through the workspace's link, the address in
# LOOMCYCLE_LINK_URL (RFC HL):
#
#   - it reads the agent's commands on the ui channel (render, patch,
#     close), applies each to its tree, keeps the tree in .fluid/tree.json,
#     and acknowledges the command only once it is applied and kept, so a
#     restarted shell reloads the tree and goes on from the next command;
#   - it publishes what the person does: an event the tree marked wake on
#     events, any other on input, and the person's local input on state.
#
# The core checks every message it publishes against the tree the agent
# sent (RFC HM §5); the checks here only keep the page from sending what
# would be refused. Standard library only.
import argparse
import json
import os
import sys
import threading
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

FLUID = 1
HERE = os.path.dirname(os.path.abspath(__file__))
STATIC = {
    "/": ("index.html", "text/html; charset=utf-8"),
    "/index.html": ("index.html", "text/html; charset=utf-8"),
    "/shell.js": ("shell.js", "text/javascript; charset=utf-8"),
    "/shell.css": ("shell.css", "text/css; charset=utf-8"),
}
IMAGE_TYPES = {
    ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
    ".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
}
MAX_BODY = 64 << 10
MAX_IMAGE = 8 << 20
# The page's own rules: scripts and styles from the shell only, images from
# the shell or inline, nothing else. A picture the agent drew cannot run.
CSP = ("default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; "
       "img-src 'self' data:; connect-src 'self'; font-src 'self'; base-uri 'none'; form-action 'none'")


def log(*a):
    sys.stderr.write("fluid-shell: " + " ".join(str(x) for x in a) + "\n")
    sys.stderr.flush()


class Refused(Exception):
    def __init__(self, code, body, retry_after):
        Exception.__init__(self, code)
        self.code, self.body, self.retry_after = code, body, retry_after


class Link:
    """The workspace's link (RFC HL §3): publish, read, ack."""

    def __init__(self, base):
        self.base = base.rstrip("/")
        # The address is a loopback: never ask a proxy.
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def call(self, method, path, body=None, timeout=30):
        req = urllib.request.Request(self.base + path, data=body, method=method)
        if body is not None:
            req.add_header("Content-Type", "application/json")
        try:
            with self.opener.open(req, timeout=timeout) as r:
                return r.read()
        except urllib.error.HTTPError as e:
            raise Refused(e.code, e.read(), e.headers.get("Retry-After"))

    def publish(self, channel, msg):
        return self.call("POST", "/publish/" + urllib.parse.quote(channel, safe=""),
                         json.dumps(msg, separators=(",", ":")).encode())

    def read(self, channel, wait_s):
        q = urllib.parse.urlencode({"wait_s": str(wait_s), "limit": "16"})
        body = self.call("GET", "/read/" + urllib.parse.quote(channel, safe="") + "?" + q, timeout=wait_s + 30)
        return json.loads(body)

    def ack(self, channel, cursor):
        self.call("POST", "/ack/" + urllib.parse.quote(channel, safe=""),
                  json.dumps({"cursor": cursor}).encode())


# --- the tree -------------------------------------------------------------

def find(root, node_id):
    """The node with this id and its parent, or (None, None)."""
    stack = [(root, None)]
    while stack:
        n, parent = stack.pop()
        if n.get("id") == node_id:
            return n, parent
        for c in n.get("children") or []:
            stack.append((c, n))
    return None, None


def apply_command(tree, cmd):
    """The tree after one command the core checked and stamped (RFC HM §2).
    The core refuses what would not apply, so a failure here is a bug: the
    caller reports it on input."""
    kind = cmd.get("kind")
    if kind == "render":
        return cmd["tree"]
    if kind == "close":
        return None
    if kind != "patch":
        raise ValueError("unknown command kind %r" % kind)
    if tree is None:
        raise ValueError("a patch with no tree")
    root = json.loads(json.dumps(tree))
    for op in cmd.get("ops") or []:
        name = op.get("op")
        if name == "replace":
            n, parent = find(root, op["id"])
            if n is None:
                raise ValueError("no node %r" % op["id"])
            if parent is None:
                root = op["node"]
            else:
                kids = parent["children"]
                kids[kids.index(n)] = op["node"]
        elif name == "update":
            n, _ = find(root, op["id"])
            if n is None:
                raise ValueError("no node %r" % op["id"])
            for k, v in (op.get("props") or {}).items():
                if k in ("id", "type", "children"):
                    continue
                if v is None:
                    n.pop(k, None)
                else:
                    n[k] = v
        elif name == "insert":
            parent, _ = find(root, op["parent"])
            if parent is None:
                raise ValueError("no parent %r" % op["parent"])
            kids = parent.setdefault("children", [])
            at = op.get("index")
            kids.insert(len(kids) if at is None else at, op["node"])
        elif name == "remove":
            n, parent = find(root, op["id"])
            if n is None or parent is None:
                raise ValueError("cannot remove %r" % op["id"])
            parent["children"].remove(n)
        else:
            raise ValueError("unknown op %r" % name)
    return root


def handler_for(node, name):
    """The node's on entry that sends event name, as (gesture, wake)."""
    for gesture, h in sorted((node.get("on") or {}).items()):
        if isinstance(h, dict) and h.get("event") == name:
            return gesture, bool(h.get("wake"))
    return None, None


def bound_inputs(root):
    out = {}
    stack = [root]
    while stack:
        n = stack.pop()
        if n.get("bind"):
            out[n["bind"]] = n
        stack.extend(n.get("children") or [])
    return out


# --- the surface ----------------------------------------------------------

class Surface:
    """The shell's state: the tree and its revision, the person's local
    input, and the frames waiting for a change."""

    def __init__(self, dir_, link):
        self.dir = dir_
        self.link = link
        self.path = os.path.join(dir_, "tree.json")
        self.cond = threading.Condition()
        self.rev = 0
        self.tree = None
        self.transition = None
        self.local = {}
        self.host = {}
        self.version = 0
        self.closed = False
        self.state_due = None
        self.load()

    def load(self):
        try:
            with open(self.path) as f:
                kept = json.load(f)
            self.rev, self.tree = int(kept.get("rev", 0)), kept.get("tree")
        except FileNotFoundError:
            pass
        except Exception:
            log("the kept tree is unreadable; starting empty:", traceback.format_exc())

    def keep(self):
        tmp = self.path + ".tmp"
        with open(tmp, "w") as f:
            json.dump({"rev": self.rev, "tree": self.tree}, f, separators=(",", ":"))
        os.replace(tmp, self.path)

    def snapshot(self):
        with self.cond:
            return {"fluid": FLUID, "rev": self.rev, "tree": self.tree, "transition": self.transition,
                    "local": self.local, "closed": self.closed}

    def apply(self, cmd):
        with self.cond:
            self.tree = apply_command(self.tree, cmd)
            self.rev = int(cmd.get("rev") or self.rev + 1)
            self.transition = cmd.get("transition")
            if self.tree is None:
                self.closed = True
            # A bound value the new tree no longer binds is dropped.
            live = bound_inputs(self.tree) if self.tree else {}
            self.local = {k: v for k, v in self.local.items() if k in live}
            self.keep()
            self.version += 1
            self.cond.notify_all()

    def wait_change(self, seen, timeout):
        with self.cond:
            self.cond.wait_for(lambda: self.version != seen, timeout=timeout)
            return self.version

    # What the person did.

    def event(self, body):
        """Publish one event of the page. Answers (status, body)."""
        node_id, name = body.get("node"), body.get("name")
        with self.cond:
            tree, rev = self.tree, self.rev
        if tree is None:
            return 409, {"error": "no_tree"}
        node, _ = find(tree, node_id)
        if node is None:
            return 409, {"error": "stale", "detail": "the page changed; no node %r" % node_id}
        gesture, wake = handler_for(node, name)
        if gesture is None:
            return 400, {"error": "undeclared", "detail": "node %r sends no event %r" % (node_id, name)}
        msg = {"fluid": FLUID, "kind": "event", "rev": rev, "node": node_id, "name": name}
        if "value" in body and body["value"] is not None:
            msg["value"] = body["value"]
        return self.publish("events" if wake else "input", msg, wake)

    def publish(self, channel, msg, wake=False):
        try:
            self.link.publish(channel, msg)
            return 202, {"ok": True, "wake": wake}
        except Refused as e:
            if e.code == 429:
                return 429, {"error": "busy", "retry_after": int(e.retry_after or 1)}
            log("publish on", channel, "refused:", e.code, e.body[:300])
            return 422 if e.code == 422 else 502, {"error": "refused", "status": e.code}
        except Exception as e:
            log("publish on", channel, "failed:", e)
            return 502, {"error": "unreachable"}

    def set_state(self, body):
        with self.cond:
            live = bound_inputs(self.tree) if self.tree else {}
            for k, v in (body.get("local") or {}).items():
                if k in live:
                    self.local[k] = v
            host = body.get("host")
            if isinstance(host, dict):
                self.host = host
            # state takes 60 publishes a minute: at most one a second.
            if self.state_due is None:
                self.state_due = time.monotonic() + 1.0
        return 202, {"ok": True}

    def flush_state(self):
        with self.cond:
            if self.state_due is None or time.monotonic() < self.state_due:
                return
            self.state_due = None
            msg = {"fluid": FLUID, "rev": self.rev}
            if self.local:
                msg["local"] = dict(self.local)
            if self.host:
                msg["host"] = dict(self.host)
        status, _ = self.publish("state", msg)
        if status == 429:
            with self.cond:
                if self.state_due is None:
                    self.state_due = time.monotonic() + 2.0


def read_commands(surface, link, stop):
    """Read the agent's commands for as long as the shell runs."""
    backoff = 1
    while not stop.is_set():
        try:
            ans = link.read("ui", 30)
            for m in ans.get("messages") or []:
                cmd = m.get("payload")
                try:
                    surface.apply(cmd)
                except Exception as e:
                    log("a command did not apply:", e)
                    surface.publish("input", {"fluid": FLUID, "kind": "error", "rev": surface.rev,
                                              "message": ("a command did not apply: %s" % e)[:1000]})
            if ans.get("messages"):
                link.ack("ui", ans["cursor"])
            backoff = 1
        except Refused as e:
            log("reading ui refused:", e.code, e.body[:300])
            stop.wait(min(backoff, 30))
            backoff *= 2
        except Exception as e:
            log("reading ui failed:", e)
            stop.wait(min(backoff, 30))
            backoff *= 2


def flush_loop(surface, stop):
    while not stop.wait(0.25):
        try:
            surface.flush_state()
        except Exception as e:
            log("state:", e)


# --- the page -------------------------------------------------------------

def make_handler(surface, root_dir):
    class Handler(BaseHTTPRequestHandler):
        server_version = "fluid-shell"
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):
            pass

        def send(self, status, body, ctype="application/json", extra=None):
            if not isinstance(body, (bytes, bytearray)):
                body = json.dumps(body, separators=(",", ":")).encode()
            self.send_response(status)
            self.send_header("Content-Type", ctype)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.send_header("X-Content-Type-Options", "nosniff")
            self.send_header("Content-Security-Policy", CSP)
            if self.close_connection:
                self.send_header("Connection", "close")
            for k, v in (extra or {}).items():
                self.send_header(k, v)
            self.end_headers()
            self.wfile.write(body)

        def path_only(self):
            return urllib.parse.urlsplit(self.path).path

        def do_GET(self):
            p = self.path_only()
            if p in STATIC:
                name, ctype = STATIC[p]
                with open(os.path.join(HERE, name), "rb") as f:
                    return self.send(200, f.read(), ctype)
            if p == "/favicon.ico":
                return self.send(204, b"", "image/x-icon")
            if p == "/tree":
                return self.send(200, surface.snapshot())
            if p == "/stream":
                return self.stream()
            if p.startswith("/files/"):
                return self.file(p[len("/files/"):])
            return self.send(404, {"error": "not_found"})

        def do_POST(self):
            p = self.path_only()
            # A refusal returns before the body is read, so the connection
            # must not carry another request: the unread body would be
            # parsed as one.
            self.close_connection = True
            # Only the page's own fetch posts here: application/json, which
            # a cross-site form cannot send without a preflight this server
            # never answers.
            ctype = (self.headers.get("Content-Type") or "").split(";")[0].strip().lower()
            if ctype != "application/json":
                return self.send(415, {"error": "unsupported_media_type"})
            try:
                n = int(self.headers.get("Content-Length") or "")
            except ValueError:
                return self.send(411, {"error": "length_required"})
            if n < 0:
                return self.send(400, {"error": "invalid_length"})
            if n > MAX_BODY:
                return self.send(413, {"error": "too_large"})
            try:
                body = json.loads(self.rfile.read(n) or b"{}")
                if not isinstance(body, dict):
                    raise ValueError("not an object")
            except Exception:
                return self.send(400, {"error": "invalid_json"})
            if p == "/event":
                status, ans = surface.event(body)
                extra = {"Retry-After": str(ans["retry_after"])} if status == 429 else None
                return self.send(status, ans, extra=extra)
            if p == "/state":
                status, ans = surface.set_state(body)
                return self.send(status, ans)
            return self.send(404, {"error": "not_found"})

        def stream(self):
            """Server-sent events: the whole surface at once, and again on
            every change. A frame that reconnects misses nothing."""
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-store")
            self.send_header("X-Accel-Buffering", "no")
            self.send_header("Connection", "close")
            self.end_headers()
            self.close_connection = True
            seen = -1
            try:
                while True:
                    now = surface.wait_change(seen, 15) if seen >= 0 else surface.version
                    if now == seen:
                        self.wfile.write(b": keep-alive\n\n")
                    else:
                        seen = now
                        data = json.dumps(surface.snapshot(), separators=(",", ":"))
                        self.wfile.write(b"event: snapshot\ndata: " + data.encode() + b"\n\n")
                    self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError, OSError):
                return

        def file(self, rel):
            """A picture of the workspace, for an image node's file. Only
            pictures, only inside the workspace, never a dot-file."""
            rel = urllib.parse.unquote(rel)
            ext = os.path.splitext(rel)[1].lower()
            if ext not in IMAGE_TYPES or any(part.startswith(".") for part in rel.split("/")):
                return self.send(404, {"error": "not_found"})
            full = os.path.realpath(os.path.join(root_dir, rel))
            if not full.startswith(root_dir + os.sep) or not os.path.isfile(full) or os.path.getsize(full) > MAX_IMAGE:
                return self.send(404, {"error": "not_found"})
            with open(full, "rb") as f:
                return self.send(200, f.read(), IMAGE_TYPES[ext])

    return Handler


def main(argv):
    ap = argparse.ArgumentParser(prog="shell.py")
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--host", default="127.0.0.1")
    args = ap.parse_args(argv)
    base = os.environ.get("LOOMCYCLE_LINK_URL", "")
    if not base:
        log("LOOMCYCLE_LINK_URL is not set: this workspace declares no channels")
        return 2
    link = Link(base)
    surface = Surface(HERE, link)
    root_dir = os.path.realpath(os.path.join(HERE, ".."))
    stop = threading.Event()
    threading.Thread(target=read_commands, args=(surface, link, stop), daemon=True).start()
    threading.Thread(target=flush_loop, args=(surface, stop), daemon=True).start()
    # Tell the agent the page is up; it renders when it is ready to.
    surface.publish("input", {"fluid": FLUID, "kind": "ready", "rev": surface.rev})
    srv = ThreadingHTTPServer((args.host, args.port), make_handler(surface, root_dir))
    srv.daemon_threads = True
    log("serving on %s:%d" % (args.host, args.port))
    try:
        srv.serve_forever()
    finally:
        stop.set()
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
