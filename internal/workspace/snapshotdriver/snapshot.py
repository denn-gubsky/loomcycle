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
# The bundle may carry "actions" (RFC IE §4.9): steps the driver takes
# once the page has drawn, through the browser's input layer, so the page
# takes them as a person's (trusted events): tap, type, clear, tap_option,
# key, wait, shot, and pick_option and type_date (RFC HM Amendment 5). Every post the page makes is answered as the intake
# would (an event: 202 with its reaction applied) and recorded with the
# step that caused it; nothing leaves the browser.
#
# Output: one line of JSON ({"notices", "errors", "width", "height",
# "actions", "posts", "shots"}), a newline, then the PNGs: one per shot
# step, then the final picture; "shots" lists their lengths in that order.
# Standard library only.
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
SETTLE = 0.3         # how long the page has to answer one action
MAX_POSTS = 200      # posts recorded, of every step together
MAX_POST_BODY = 16384
TOTAL = 40.0         # the whole run; the worker kills it at 45 s
# A test may give the run longer: a CI runner busy with -race suites can
# starve the browser past 40 s. The worker never sets it.
_TEST_TOTAL = os.environ.get("LOOMCYCLE_SNAPSHOT_TEST_TOTAL_S", "")
if _TEST_TOTAL:
    try:
        TOTAL = min(max(float(_TEST_TOTAL), 1.0), 600.0)
    except ValueError:
        pass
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
        self.step = -1   # the action being taken; -1 while the page draws
        self.posts = []  # what the page posted, with its step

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
            # The page's origin is opaque (its CSP sandboxes it), so a JSON
            # post is preceded by a CORS preflight; answered as the server
            # answers a frame's (workspace_exposure_frame.go), never with
            # credentials.
            cors = [{"name": "Access-Control-Allow-Origin", "value": "*"}]
            if method == "OPTIONS" and path in posts:
                self.send("Fetch.fulfillRequest", {"requestId": p["requestId"], "responseCode": 204, "responseHeaders": cors + [
                    {"name": "Access-Control-Allow-Methods", "value": "POST"},
                    {"name": "Access-Control-Allow-Headers", "value": "Content-Type"},
                    {"name": "Access-Control-Max-Age", "value": "600"}]}, on)
                return
            if method == "POST" and path in posts:
                if len(self.posts) < MAX_POSTS:
                    self.posts.append({"step": self.step, "path": path, "body": (req.get("postData") or "")[:MAX_POST_BODY]})
                if path.endswith("/_fluid/event"):
                    # As the intake answers an event whose reaction or
                    # theme was applied: the page keeps what it drew.
                    body = base64.b64encode(b'{"id":"snapshot","reaction":"applied","theme":"applied"}').decode()
                    self.send("Fetch.fulfillRequest", {"requestId": p["requestId"], "responseCode": 202,
                                                       "responseHeaders": cors + [{"name": "Content-Type", "value": "application/json"}], "body": body}, on)
                else:
                    self.send("Fetch.fulfillRequest", {"requestId": p["requestId"], "responseCode": 204, "responseHeaders": cors}, on)
                return
        self.send("Fetch.failRequest", {"requestId": p["requestId"], "errorReason": "BlockedByClient"}, on)


# The keys a key step may press: name to (code, key code, text).
KEYS = {
    "Enter": ("Enter", 13, "\r"), "Tab": ("Tab", 9, ""), "Escape": ("Escape", 27, ""),
    "ArrowUp": ("ArrowUp", 38, ""), "ArrowDown": ("ArrowDown", 40, ""),
    "ArrowLeft": ("ArrowLeft", 37, ""), "ArrowRight": ("ArrowRight", 39, ""), "Space": ("Space", 32, " "),
}

# FIND reads where a node is and whether a person could act on it. It reads
# the page and changes nothing but its scroll; it calls none of the shell's
# functions. %s is the node id as JSON; %d the option, or -1.
FIND = """(() => {
  const el = document.querySelector('[data-fl-id="' + CSS.escape(%s) + '"]');
  if (!el) return {r: "not_found"};
  if (el.classList.contains("fl-component-placeholder")) return {r: "skipped"};
  let t = el;
  const opt = %d;
  if (opt >= 0) { const o = el.querySelectorAll("label")[opt]; if (!o) return {r: "not_found"}; t = o; }
  t.scrollIntoView({block: "center", inline: "center"});
  const b = t.getBoundingClientRect();
  if (b.width === 0 || b.height === 0 || getComputedStyle(t).visibility === "hidden") return {r: "hidden"};
  const f = t.matches("input, textarea, button, select") ? t : t.querySelector("input, textarea, button, select");
  if ((f && f.disabled) || t.getAttribute("aria-disabled") === "true") return {r: "disabled"};
  const x = b.left + b.width / 2, y = b.top + b.height / 2;
  const at = document.elementFromPoint(x, y);
  if (!at || !(t === at || t.contains(at))) return {r: "covered"};
  return {x, y};
})()"""


# PICK reads where an option of a dropdown (a choices' select) is, as FIND
# does for a node. A single select is opened first: the shell draws its
# picker in the page (appearance: base-select), where a click lands as on
# any element; a browser without that draws a native popup no input event
# reaches, and the step fails "hidden". %s is the node id as JSON; %d the
# option's index among the node's options.
PICK = """(() => {
  const el = document.querySelector('[data-fl-id="' + CSS.escape(%s) + '"]');
  if (!el) return {r: "not_found"};
  const s = el.querySelector("select");
  if (!s) return {r: "not_a_field"};
  if (s.disabled) return {r: "disabled"};
  const o = s.querySelector('option[value="%d"]');
  if (!o) return {r: "not_found"};
  const opening = !s.multiple && !s.matches(":open");
  const t = opening ? s : o;
  t.scrollIntoView({block: "nearest", inline: "nearest"});
  const b = t.getBoundingClientRect();
  if (b.width === 0 || b.height === 0) return {r: "hidden"};
  const x = b.left + b.width / 2, y = b.top + b.height / 2;
  const at = document.elementFromPoint(x, y);
  if (!at || !(t === at || t.contains(at))) return {r: "covered"};
  return {x, y, opening, multiple: s.multiple, mac: /^Mac/.test(navigator.platform)};
})()"""

# PART reads where a part of a layout node is (RFC HM §A5.4), as FIND does
# for a node: the shell marks a tabs' tabs, a section's summary and a
# dialog's close button data-fl-part, and a part belongs to the nearest node
# around it, so a nested node's parts are not its parent's. %s is the node
# id as JSON, %s the part's name as JSON, %s the key the part must carry
# (null for any; RFC HM §A5.5, §A5.6: a table's row, a list item's action,
# a rating's star), compared as the shell writes it (JSON.stringify), %d its
# index among the node's own.
PART = """(() => {
  const el = document.querySelector('[data-fl-id="' + CSS.escape(%s) + '"]');
  if (!el) return {r: "not_found"};
  const name = %s, want = %s;
  const t = [...el.querySelectorAll("[data-fl-part]")].filter((p) => p.dataset.flPart === name && p.closest("[data-fl-id]") === el
    && (want === null || p.dataset.flKey === JSON.stringify(want)))[%d];
  if (!t) return {r: "not_found"};
  t.scrollIntoView({block: "center", inline: "center"});
  const b = t.getBoundingClientRect();
  if (b.width === 0 || b.height === 0 || getComputedStyle(t).visibility === "hidden") return {r: "hidden"};
  if (t.disabled || t.getAttribute("aria-disabled") === "true") return {r: "disabled"};
  const x = b.left + b.width / 2, y = b.top + b.height / 2;
  const at = document.elementFromPoint(x, y);
  if (!at || !(t === at || t.contains(at))) return {r: "covered"};
  return {x, y};
})()"""

# The parts PART may name, and those it finds by their key.
LAYOUT_PARTS = ("tab", "summary", "close", "tile")
KEYED_PARTS = ("row", "action", "star")

# INPUT_OF is the node's own input element, for its parts.
INPUT_OF = """document.querySelector('[data-fl-id="' + CSS.escape(%s) + '"] input')"""

# The parts of a date or time field as Chrome draws them in its user-agent
# shadow tree, by the pseudo it names each with.
DATE_PART = "-webkit-datetime-edit-"
DATE_PARTS = ("year", "month", "day", "hour", "minute", "ampm")


def date_parts(cdp, node):
    """The parts of the node's date field, in the order drawn, or None."""
    oid = cdp.call("Runtime.evaluate", {"expression": INPUT_OF % json.dumps(node)}).get("result", {}).get("objectId")
    if not oid:
        return None
    tree = cdp.call("DOM.describeNode", {"objectId": oid, "depth": -1, "pierce": True}).get("node", {})
    parts, stack = [], [tree]
    while stack:
        n = stack.pop()
        attrs = n.get("attributes") or []
        for k, v in zip(attrs[::2], attrs[1::2]):
            if k == "pseudo" and v.startswith(DATE_PART) and v.endswith("-field"):
                part = v[len(DATE_PART):-len("-field")]
                if part in DATE_PARTS:
                    parts.append(part)
        stack.extend(reversed((n.get("shadowRoots") or []) + (n.get("children") or [])))
    return parts


def type_chars(cdp, text):
    for ch in text:
        cdp.call("Input.dispatchKeyEvent", {"type": "keyDown", "key": ch, "text": ch})
        cdp.call("Input.dispatchKeyEvent", {"type": "keyUp", "key": ch})


def type_date(cdp, node, value):
    """Types a date_input's value (YYYY-MM-DD, HH:MM or YYYY-MM-DDTHH:MM,
    the core checked it) part by part, in the order the field draws them:
    the browser's locale decides it, and a field takes no pasted text."""
    parts = date_parts(cdp, node)
    if not parts:
        return "not_a_field"
    date, _, clock = value.partition("T") if "-" in value else ("", "", value)
    v = {}
    if date:
        v["year"], v["month"], v["day"] = date.split("-")
    if clock:
        h, v["minute"] = clock.split(":")
        hour = int(h)
        v["hour"] = "%02d" % ((hour % 12 or 12) if "ampm" in parts else hour)
        v["ampm"] = "A" if hour < 12 else "P"
    if any(p not in v for p in parts):
        return "not_a_field"
    # Each part from the first one: a click may have landed on any part,
    # and whether a full part moves on by itself depends on its bounds (a
    # year moves on after four digits only when its max has four).
    for i, p in enumerate(parts):
        for _ in parts:
            press(cdp, "ArrowLeft")
        for _ in range(i):
            press(cdp, "ArrowRight")
        type_chars(cdp, v[p])
    return None


def evaluate(cdp, expr):
    r = cdp.call("Runtime.evaluate", {"expression": expr, "returnByValue": True})
    return r.get("result", {}).get("value")


def click(cdp, x, y, modifiers=0, move=True):
    # move=False for an option of a list box: there a move after an earlier
    # click extends the pick to a range, as a drag would.
    for t in (("mouseMoved",) if move else ()) + ("mousePressed", "mouseReleased"):
        cdp.call("Input.dispatchMouseEvent", {"type": t, "x": x, "y": y, "button": "left", "buttons": 1 if t == "mousePressed" else 0,
                                              "clickCount": 1, "modifiers": modifiers})


def press(cdp, name, commands=None, modifiers=0):
    code, vk, text = KEYS.get(name, (name, 0, ""))
    down = {"type": "keyDown" if text else "rawKeyDown", "key": name if name != "Space" else " ", "code": code,
            "windowsVirtualKeyCode": vk, "modifiers": modifiers}
    if text:
        down["text"] = text
    if commands:
        down["commands"] = commands
    cdp.call("Input.dispatchKeyEvent", down)
    cdp.call("Input.dispatchKeyEvent", {"type": "keyUp", "key": down["key"], "code": code, "windowsVirtualKeyCode": vk, "modifiers": modifiers})


def act(cdp, a):
    """Takes one step; returns None, or the reason it could not."""
    op = a.get("op")
    if op == "wait":
        cdp.pump(min(max(int(a.get("ms", 0)), 0), 2000) / 1000.0)
        return None
    if op == "key":
        if a.get("key") not in KEYS:
            return "invalid"
        press(cdp, a["key"])
        return None
    if op == "pick_option":
        return pick_option(cdp, str(a.get("node", "")), int(a.get("index", -1)))
    if op == "tap_part":
        part, index = a.get("text"), int(a.get("index", -1))
        want = None
        if part in KEYED_PARTS:
            # The key is the core's JSON; read back and written into the
            # script as a value, never as code.
            try:
                want = json.loads(str(a.get("match", "")))
            except ValueError:
                return "invalid"
            if want is None:
                return "invalid"
        elif part not in LAYOUT_PARTS:
            return "invalid"
        if index < 0:
            return "invalid"
        found = evaluate(cdp, PART % (json.dumps(str(a.get("node", ""))), json.dumps(part), json.dumps(want), index))
        if not isinstance(found, dict):
            return "not_found"
        if "r" in found:
            return found["r"]
        click(cdp, found["x"], found["y"])
        return None
    if op not in ("tap", "type", "clear", "tap_option", "type_date"):
        return "invalid"
    opt = int(a.get("index", -1)) if op == "tap_option" else -1
    if op == "tap_option" and opt < 0:
        return "not_found"
    found = evaluate(cdp, FIND % (json.dumps(str(a.get("node", ""))), opt))
    if not isinstance(found, dict):
        return "not_found"
    if "r" in found:
        return found["r"]
    click(cdp, found["x"], found["y"])
    if op == "type_date":
        focused = evaluate(cdp, "(() => { const e = document.activeElement; return !!e && e.tagName === 'INPUT' && !!e.closest('[data-fl-id]'); })()")
        return type_date(cdp, str(a.get("node", "")), str(a.get("text", ""))) if focused else "not_a_field"
    if op in ("type", "clear"):
        focused = evaluate(cdp, "(() => { const e = document.activeElement; return !!e && (e.tagName === 'INPUT' || e.tagName === 'TEXTAREA' || e.isContentEditable); })()")
        if not focused:
            return "not_a_field"
        if op == "clear":
            press(cdp, "a", commands=["selectAll"])
            cdp.call("Input.dispatchKeyEvent", {"type": "rawKeyDown", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8})
            cdp.call("Input.dispatchKeyEvent", {"type": "keyUp", "key": "Backspace", "code": "Backspace", "windowsVirtualKeyCode": 8})
        else:
            cdp.call("Input.insertText", {"text": str(a.get("text", ""))[:2000]})
    return None


def pick_option(cdp, node, index):
    """Picks the option of a dropdown, as a person would: opens a single
    select's picker and clicks the option; on a multiple one (a list box)
    clicks it with the platform's toggle key (Cmd on macOS, Ctrl
    elsewhere), which adds it to the pick or takes it out."""
    if index < 0:
        return "not_found"
    found = evaluate(cdp, PICK % (json.dumps(node), index))
    if isinstance(found, dict) and found.get("opening"):
        click(cdp, found["x"], found["y"])
        cdp.pump(0.15)
        found = evaluate(cdp, PICK % (json.dumps(node), index))
        if isinstance(found, dict) and found.get("opening"):
            return "hidden"  # the picker never opened in the page
    if not isinstance(found, dict):
        return "not_found"
    if "r" in found:
        return found["r"]
    if found.get("multiple"):
        click(cdp, found["x"], found["y"], 4 if found.get("mac") else 2, move=False)
    else:
        click(cdp, found["x"], found["y"])
    return None


def shoot(cdp, width, height, scale, full, max_h):
    shot_h = height
    if full:
        h = evaluate(cdp, "Math.ceil(document.documentElement.scrollHeight)")
        if isinstance(h, int):
            shot_h = max(height, min(h, max_h))
        cdp.call("Emulation.setDeviceMetricsOverride", {"width": width, "height": shot_h, "deviceScaleFactor": scale, "mobile": False})
        cdp.call("Runtime.evaluate", {"expression": "new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))", "awaitPromise": True})
    png = base64.b64decode(cdp.call("Page.captureScreenshot", {"format": "png"})["data"])
    if full:
        cdp.call("Emulation.setDeviceMetricsOverride", {"width": width, "height": height, "deviceScaleFactor": scale, "mobile": False})
    return png, shot_h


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
        # No key store: the cookie store waits for its encryption key before
        # it answers, and Fetch.requestPaused waits for the request's
        # cookies. On macOS that key comes from the Keychain, which can take
        # tens of seconds to answer (or never does for a scratch HOME); the
        # navigation's pause is then never reported and the snapshot hangs.
        # The profile is thrown away, so nothing needs the real key store.
        # (--use-mock-keychain is the macOS switch, --password-store=basic
        # the Linux one; each browser ignores the other's.)
        keys = ["--use-mock-keychain", "--password-store=basic"]
        proc = subprocess.Popen([browser] + switches + keys + ["--remote-debugging-pipe", "--user-data-dir=" + os.path.join(d, "profile"), "about:blank"],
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

        results, shots = [], []
        actions = bundle.get("actions") or []
        for i, a in enumerate(actions[:20]):
            cdp.step = i
            if a.get("op") == "shot":
                if len(shots) < 4:
                    shots.append(shoot(cdp, width, height, scale, full, max_h)[0])
                results.append({"step": i, "ok": True})
                continue
            why = act(cdp, a)
            results.append({"step": i, "ok": why is None} if why is None else {"step": i, "ok": False, "reason": why})
            # The page answers the step: its handlers run, a post is
            # answered, a prepared reaction is drawn.
            cdp.pump(SETTLE)
            if why is not None:
                break
        cdp.step = len(actions)
        if actions:
            # What the page notices now, after the steps.
            again = evaluate(cdp, "window.__fluidSnapshotNotices ? JSON.stringify(window.__fluidSnapshotNotices()) : ''")
            if again:
                state["notices"] = json.loads(again)
        png, shot_h = shoot(cdp, width, height, scale, full, max_h)
        shots.append(png)
        head = {"notices": state.get("notices") or [], "errors": state.get("errors") or [], "width": width, "height": shot_h,
                "actions": results, "posts": cdp.posts, "shots": [len(p) for p in shots]}
        out = sys.stdout.buffer
        out.write(json.dumps(head).encode() + b"\n")
        for p in shots:
            out.write(p)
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
