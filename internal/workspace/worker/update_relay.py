# The update relay (RFC GW P9 plan §3.4, owner ruling D-P9-66): started by
# the worker inside a workspace's container session, it listens on the
# session's own loopback, which nothing outside the session reaches, and
# hands each update a server posts to the worker.
#
# It writes "P<port> <secret>\n" once listening: the address is
# http://127.0.0.1:<port>/<secret>. The secret (256 bits, made here) and an
# exact Host check keep a page a browser in the session renders, and a
# rebound DNS name, from posting: in a linked workspace a post can be
# published on a channel that wakes the agent (RFC HL D9). Anything else is
# a 404 with no body, before the method or the body is looked at.
#
# For each POST to the address it writes
# "U", the body's length (4 bytes, big endian) and the body, then reads one
# byte from the worker: "A" (queued: 202) or "F" (the queue is full: 429).
# A body over the bound (argv[1]) is 413; another method 405, all with no
# body. One request at a time.
#
# Before a 413 the relay reads and drops the body, up to DRAIN bytes, as
# Go's net/http server does (256 KiB): a client still writing it then gets
# the answer, not a broken pipe. A body longer than that is cut off with
# the connection, so a server cannot make the relay read without end.
import hmac
import secrets
import socket
import struct
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

DRAIN = 256 * 1024


def main():
    if len(sys.argv) != 2 or not sys.argv[1].isdigit():
        sys.stderr.write("update relay: takes one argument, the size bound\n")
        return 2
    limit = int(sys.argv[1])
    out = sys.stdout.buffer
    ack = sys.stdin.buffer
    want = ("/" + secrets.token_hex(32)).encode()

    class H(BaseHTTPRequestHandler):
        timeout = 30

        def _end(self, code):
            self.send_response(code)
            self.send_header("Content-Length", "0")
            self.send_header("Connection", "close")
            self.end_headers()

        def _ours(self):
            # The Host and the path first, compared whole.
            return self.headers.get("Host") == self.server.host and hmac.compare_digest(self.path.encode(), want)

        def _refuse(self):
            self._end(405 if self._ours() else 404)

        do_GET = do_PUT = do_DELETE = do_PATCH = do_HEAD = do_OPTIONS = _refuse

        def do_POST(self):
            if not self._ours():
                self._end(404)
                return
            try:
                n = int(self.headers.get("Content-Length") or "-1")
            except ValueError:
                n = -1
            if n < 0:
                self._end(411)
                return
            if n > limit:
                left = min(n, DRAIN)
                while left > 0:
                    chunk = self.rfile.read(min(left, 65536))
                    if not chunk:
                        break
                    left -= len(chunk)
                self._end(413)
                return
            body = self.rfile.read(n)
            if len(body) != n:
                self._end(400)
                return
            out.write(b"U" + struct.pack(">I", n) + body)
            out.flush()
            a = ack.read(1)
            if not a:
                sys.exit(0)
            self._end(202 if a == b"A" else 429)

        def log_message(self, *a):
            pass

    srv = HTTPServer(("127.0.0.1", 0), H)
    srv.socket.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.host = "127.0.0.1:%d" % srv.server_address[1]
    out.write(b"P%d %s\n" % (srv.server_address[1], want[1:]))
    out.flush()
    srv.serve_forever()


if __name__ == "__main__":
    sys.exit(main())
