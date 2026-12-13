#!/usr/bin/env python3
# The snapshot driver (RFC IE §4.2): draws a FluidUI surface's page in the
# session's Chromium and prints a picture of it. Shipped read-only in the
# browser session image at /opt/loomcycle/drivers/snapshot.py; the worker
# runs it with the page's bundle on standard input:
#
#   snapshot.py <width> <height> <scale> <full_height 0|1> <max_height> -- <chromium switches...>
#
# The bundle is JSON: {"entry": <the page's path>, "files": {<path>:
# {"headers": {...}, "body": <base64>}}, "posts": [<path>...]}. Nothing is
# served on any port: the browser is driven over --remote-debugging-pipe,
# every request it makes is intercepted (CDP Fetch) and answered from the
# bundle, or failed. A request that escaped interception would meet the
# worker's proxy switches, which send everything to an address where
# nothing answers.
#
# Output: one line of JSON ({"notices", "errors", "width", "height"}), a
# newline, then the PNG. Standard library only.
import base64
import fcntl
import json
import os
import select
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.parse

PAGE_WAIT = 20.0     # how long the page has to draw and say it is done
TOTAL = 40.0         # the whole run; the worker kills it at 45 s
ORIGIN = "fluid.snapshot"
ERR = None  # the browser's standard error, for a failure's message


def fail(msg):
    tail = ""
    if ERR:
        try:
            with open(ERR, "rb") as f:
                tail = f.read()[-400:].decode("utf-8", "replace").strip()
        except OSError:
            pass
    sys.stderr.write((msg + (": " + tail if tail else ""))[:600] + "\n")
    sys.exit(1)


def high_fd(fd):
    # Above 4, so placing the pipe's ends at 3 and 4 in the child never
    # overwrites the other end.
    n = fcntl.fcntl(fd, fcntl.F_DUPFD, 10)
    os.close(fd)
    return n


class CDP:
    def __init__(self, wfd, rfd, bundle, deadline):
        self.w, self.r = wfd, rfd
        self.buf = b""
        self.queue = []  # messages read but not yet handled
        self.next_id = 0
        self.bundle = bundle
        self.deadline = deadline
        self.session = None

    def send(self, method, params=None, session=True):
        # session: True for the page's, False for the browser's, or a
        # session id (the one a paused request came on).
        self.next_id += 1
        msg = {"id": self.next_id, "method": method, "params": params or {}}
        sid = self.session if session is True else (session or None)
        if sid:
            msg["sessionId"] = sid
        data = json.dumps(msg).encode() + b"\0"
        while data:
            n = os.write(self.w, data)
            data = data[n:]
        return self.next_id

    def messages(self, timeout):
        if self.queue:
            out, self.queue = self.queue, []
            return out
        left = min(timeout, self.deadline - time.monotonic())
        if left <= 0:
            fail("the browser did not answer in time")
        ready, _, _ = select.select([self.r], [], [], left)
        if not ready:
            return []
        chunk = os.read(self.r, 1 << 20)
        if not chunk:
            fail("the browser ended")
        self.buf += chunk
        out = []
        while b"\0" in self.buf:
            raw, self.buf = self.buf.split(b"\0", 1)
            out.append(json.loads(raw))
        return out

    def call(self, method, params=None, session=True):
        want = self.send(method, params, session)
        while True:
            msgs = self.messages(1.0)
            for i, m in enumerate(msgs):
                if m.get("id") == want:
                    # What came after the answer is handled later, never
                    # dropped: a paused request among it would hang.
                    self.queue = msgs[i + 1:] + self.queue
                    if "error" in m:
                        fail("%s: %s" % (method, m["error"].get("message", "")))
                    return m.get("result", {})
                self.event(m)

    def pump(self, seconds):
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            for m in self.messages(max(end - time.monotonic(), 0.001)):
                self.event(m)

    def event(self, m):
        if m.get("method") != "Fetch.requestPaused":
            return
        p = m["params"]
        on = m.get("sessionId") or False
        req = p["request"]
        u = urllib.parse.urlsplit(req["url"])
        path, method = u.path, req.get("method", "GET")
        files, posts = self.bundle["files"], self.bundle.get("posts", [])
        if u.scheme == "http" and u.netloc == ORIGIN:
            f = files.get(path) or files.get(urllib.parse.unquote(path))
            if f is not None and method in ("GET", "HEAD"):
                headers = [{"name": k, "value": v} for k, v in f.get("headers", {}).items()]
                self.send("Fetch.fulfillRequest", {"requestId": p["requestId"], "responseCode": 200,
                                                   "responseHeaders": headers, "body": f.get("body", "")}, on)
                return
            if method == "POST" and path in posts:
                self.send("Fetch.fulfillRequest", {"requestId": p["requestId"], "responseCode": 204, "responseHeaders": []}, on)
                return
        self.send("Fetch.failRequest", {"requestId": p["requestId"], "errorReason": "BlockedByClient"}, on)


def main():
    argv = sys.argv[1:]
    if "--" not in argv:
        fail("usage: snapshot.py <width> <height> <scale> <full_height> <max_height> -- <switches>")
    sep = argv.index("--")
    try:
        width, height, scale, full, max_h = (int(a) for a in argv[:sep])
    except ValueError:
        fail("the viewport arguments are not numbers")
    switches = argv[sep + 1:]
    bundle = json.load(sys.stdin)
    if not isinstance(bundle.get("files"), dict) or not isinstance(bundle.get("entry"), str):
        fail("the bundle has no page")

    deadline = time.monotonic() + TOTAL
    d = tempfile.mkdtemp(prefix="loomcycle-snap.", dir="/tmp")
    proc = None
    try:
        to_r, to_w = os.pipe()
        from_r, from_w = os.pipe()
        to_r, to_w, from_r, from_w = (high_fd(f) for f in (to_r, to_w, from_r, from_w))

        def child():
            os.dup2(to_r, 3)
            os.dup2(from_w, 4)

        env = {"HOME": d, "XDG_CONFIG_HOME": d, "XDG_CACHE_HOME": d, "PATH": os.environ.get("PATH", "/usr/bin:/bin")}
        browser = os.environ.get("LOOMCYCLE_SNAPSHOT_BROWSER") or "chromium"
        global ERR
        ERR = os.path.join(d, "err")
        err = open(ERR, "wb")
        proc = subprocess.Popen([browser] + switches + ["--remote-debugging-pipe", "--user-data-dir=" + os.path.join(d, "profile"), "about:blank"],
                                stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=err, env=env,
                                # 3 and 4 are kept too: the child closes what
                                # pass_fds does not name after preexec_fn has
                                # placed the pipe's ends there.
                                pass_fds=(3, 4, to_r, from_w), preexec_fn=child)
        os.close(to_r)
        os.close(from_w)
        cdp = CDP(to_w, from_r, bundle, deadline)

        targets = cdp.call("Target.getTargets", session=False).get("targetInfos", [])
        page = next((t["targetId"] for t in targets if t.get("type") == "page"), None)
        if page is None:
            page = cdp.call("Target.createTarget", {"url": "about:blank"}, session=False)["targetId"]
        cdp.session = cdp.call("Target.attachToTarget", {"targetId": page, "flatten": True}, session=False)["sessionId"]
        # On the page's session, the navigation included. A snapshot draws
        # no frame or worker (custom components are placeholders), and
        # anything that escaped would meet the proxy switches.
        cdp.call("Fetch.enable", {"patterns": [{"urlPattern": "*"}]})
        cdp.call("Page.enable")
        cdp.call("Emulation.setDeviceMetricsOverride", {"width": width, "height": height, "deviceScaleFactor": scale, "mobile": False})
        cdp.call("Page.navigate", {"url": "http://" + ORIGIN + bundle["entry"]})

        state = None
        wait_end = time.monotonic() + PAGE_WAIT
        while time.monotonic() < wait_end:
            r = cdp.call("Runtime.evaluate", {"expression": "window.__fluidSnapshot && window.__fluidSnapshot.done ? JSON.stringify(window.__fluidSnapshot) : ''", "returnByValue": True})
            v = r.get("result", {}).get("value")
            if v:
                state = json.loads(v)
                break
            cdp.pump(0.1)
        if state is None:
            state = {"notices": [], "errors": ["the page did not finish drawing within %d s" % PAGE_WAIT]}

        shot_h = height
        if full:
            r = cdp.call("Runtime.evaluate", {"expression": "Math.ceil(document.documentElement.scrollHeight)", "returnByValue": True})
            h = r.get("result", {}).get("value")
            if isinstance(h, int):
                shot_h = max(height, min(h, max_h))
            cdp.call("Emulation.setDeviceMetricsOverride", {"width": width, "height": shot_h, "deviceScaleFactor": scale, "mobile": False})
            cdp.call("Runtime.evaluate", {"expression": "new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))", "awaitPromise": True})
        png = base64.b64decode(cdp.call("Page.captureScreenshot", {"format": "png"})["data"])
        head = {"notices": state.get("notices") or [], "errors": state.get("errors") or [], "width": width, "height": shot_h}
        out = sys.stdout.buffer
        out.write(json.dumps(head).encode() + b"\n")
        out.write(png)
        out.flush()
        try:
            cdp.send("Browser.close", session=False)
        except OSError:
            pass
    finally:
        if proc is not None:
            try:
                proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
        shutil.rmtree(d, ignore_errors=True)


if __name__ == "__main__":
    main()
