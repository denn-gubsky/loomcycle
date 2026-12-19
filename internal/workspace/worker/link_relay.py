# The link relay (RFC HL §3, plan B11): started by the worker inside a
# linked workspace's container session, it serves the workspace's link
# address on the session's own loopback and hands each call to the worker,
# which carries it to the runtime and hands the answer back.
#
# argv: the largest body a call carries, the most calls in flight, the
# largest answer frame the worker sends, and optionally the address's name in
# refusals (default "link"; the app address of RFC IO runs its own instance,
# with its own secret and bounds, as "app address") and the seconds it waits
# for an answer (default 120). A call it stops waiting for is told to the
# worker ("C<id><0>"), which cancels it, so a call answered 504 does not run
# on unseen.
#
# It writes "P<port> <secret>\n" once listening: the address is
# http://127.0.0.1:<port>/<secret>/. The secret (256 bits, made here) keeps a
# page a browser in the session renders from calling the link, and the Host
# check a rebound DNS name; a process of the session reaches the address
# anyway, as the host engine's processes reach theirs.
#
# For each call it writes "Q", the call's id and the frame's length (4 bytes
# each, big endian) and a JSON frame {method, path, query, body (base64)},
# where path is what follows the secret. The worker answers on stdin with
# "A", the id, the length and {status, retry_after, allow, body (base64)}.
# Calls are answered by id, so a long read does not hold up a publish. Past
# the bound in flight a call is answered 429 here. An answer frame over its
# bound is read and dropped, and its call answered 502: the relay never ends
# on one. The relay ends when its stdin ends or carries anything else out of
# shape.
import base64
import hmac
import json
import os
import secrets
import socket
import struct
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DRAIN = 256 * 1024
MAX_TARGET = 4096
# A read waits up to a minute at the runtime; past this the call is given up.
ANSWER_WAIT = 120


def main():
    if len(sys.argv) not in (4, 5, 6) or not all(a.isdigit() for a in sys.argv[1:4]) or (len(sys.argv) == 6 and not sys.argv[5].isdigit()):
        sys.stderr.write("link relay: takes the body bound, the calls in flight, the answer bound, a name and an answer wait\n")
        return 2
    limit, inflight, max_answer = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
    what = sys.argv[4] if len(sys.argv) >= 5 else "link"
    answer_wait = int(sys.argv[5]) if len(sys.argv) == 6 else ANSWER_WAIT
    body_word = "message" if what == "link" else "request"
    out = sys.stdout.buffer
    src = sys.stdin.buffer
    secret = secrets.token_hex(32).encode()
    out_lock = threading.Lock()
    waiting = {}
    waiting_lock = threading.Lock()
    next_id = [0]
    slots = threading.BoundedSemaphore(inflight)

    def answers():
        # The worker's answers, by id; anything out of shape ends the relay.
        while True:
            head = src.read(9)
            if len(head) != 9 or head[:1] != b"A":
                os._exit(0)
            cid, n = struct.unpack(">II", head[1:])
            frame = None
            if n > max_answer:
                left = n
                while left > 0:
                    chunk = src.read(min(left, 65536))
                    if not chunk:
                        os._exit(0)
                    left -= len(chunk)
            else:
                frame = src.read(n)
                if len(frame) != n:
                    os._exit(0)
            with waiting_lock:
                slot = waiting.pop(cid, None)
            if slot is not None:
                slot[1] = frame
                slot[0].set()

    class H(BaseHTTPRequestHandler):
        timeout = 30
        protocol_version = "HTTP/1.1"

        def _send(self, code, body=b"", retry_after=0, allow=""):
            self.send_response(code)
            if body:
                self.send_header("Content-Type", "application/json")
            if retry_after:
                self.send_header("Retry-After", str(retry_after))
            if allow:
                self.send_header("Allow", allow)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Connection", "close")
            self.end_headers()
            if body:
                self.wfile.write(body)
            self.close_connection = True

        def _refuse(self, code, cls, detail, retry_after=0):
            self._send(code, json.dumps({"error": cls, "detail": detail}).encode(), retry_after)

        def _call(self):
            # The Host and the secret first, before anything else about the
            # request is looked at: no answer tells one wrong part from another.
            target = self.path
            if len(target) > MAX_TARGET:
                self._send(404)
                return
            path, _, query = target.partition("?")
            first, _, rest = path.lstrip("/").partition("/")
            if self.headers.get("Host") != self.server.host or not hmac.compare_digest(first.encode(), secret):
                self._send(404)
                return
            if self.command not in ("GET", "POST"):
                self._send(405, b"", 0, "GET, POST")
                return
            body = b""
            if self.command == "POST":
                try:
                    n = int(self.headers.get("Content-Length") or "-1")
                except ValueError:
                    n = -1
                if n < 0:
                    self._refuse(411, "invalid", "a call's body needs a Content-Length")
                    return
                if n > limit:
                    left = min(n, DRAIN)
                    while left > 0:
                        chunk = self.rfile.read(min(left, 65536))
                        if not chunk:
                            break
                        left -= len(chunk)
                    self._refuse(413, "too_large", "a %s is at most %d bytes" % (body_word, limit))
                    return
                body = self.rfile.read(n)
                if len(body) != n:
                    self._send(400)
                    return
            if not slots.acquire(blocking=False):
                self._refuse(429, "rate_limited", "too many calls on the %s at once" % what, 1)
                return
            try:
                self._forward(rest, query, body)
            finally:
                slots.release()

        def _forward(self, rest, query, body):
            ev = threading.Event()
            slot = [ev, None]
            with waiting_lock:
                next_id[0] = (next_id[0] + 1) & 0xFFFFFFFF
                cid = next_id[0]
                waiting[cid] = slot
            frame = json.dumps({"method": self.command, "path": rest, "query": query,
                                "body": base64.b64encode(body).decode()}).encode()
            with out_lock:
                out.write(b"Q" + struct.pack(">II", cid, len(frame)) + frame)
                out.flush()
            if not ev.wait(answer_wait):
                with waiting_lock:
                    gone = waiting.pop(cid, None)
                if gone is not None:
                    with out_lock:
                        out.write(b"C" + struct.pack(">II", cid, 0))
                        out.flush()
                self._refuse(504, "unavailable", "the runtime did not answer in time; try again")
                return
            if slot[1] is None:
                self._refuse(502, "unavailable", "the runtime's answer is over the %s's bound" % what)
                return
            try:
                a = json.loads(slot[1])
                code = int(a.get("status", 502))
                if code < 100 or code > 599:
                    code = 502
                self._send(code, base64.b64decode(a.get("body") or ""), int(a.get("retry_after") or 0), str(a.get("allow") or ""))
            except (ValueError, TypeError):
                self._refuse(502, "unavailable", "the runtime's answer could not be read")

        do_GET = do_POST = do_PUT = do_DELETE = do_PATCH = do_HEAD = do_OPTIONS = _call

        def log_message(self, *a):
            pass

    class S(ThreadingHTTPServer):
        # Above the calls in flight, so a burst is answered (429 past the
        # bound) rather than reset at the listen queue.
        request_queue_size = 64
        daemon_threads = True

    srv = S(("127.0.0.1", 0), H)
    srv.socket.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    port = srv.server_address[1]
    srv.host = "127.0.0.1:%d" % port
    threading.Thread(target=answers, daemon=True).start()
    out.write(b"P%d %s\n" % (port, secret))
    out.flush()
    srv.serve_forever()


if __name__ == "__main__":
    sys.exit(main())
