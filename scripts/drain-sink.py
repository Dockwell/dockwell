# SPDX-License-Identifier: AGPL-3.0-only
"""Loopback-only, TLS Loki receiver for footprint and overload measurements."""
import gzip
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import ssl
import sys

root = Path(sys.argv[1])


class Sink(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def answer(self, status):
        self.send_response(status)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def do_GET(self):
        self.answer(403)

    def do_POST(self):
        data = self.rfile.read(int(self.headers["Content-Length"]))
        records = json.loads(gzip.decompress(data))["streams"]
        check = records[0]["values"][0][1] == "dockwell.check"
        key = "second" if self.path.startswith("/second/") else "first"
        if not check and (root / (key + ".stall")).exists():
            self.answer(503)
            return
        if not check:
            with (root / (key + ".sent")).open("a") as log:
                print(len(records), file=log)
        self.answer(204)

    def log_message(self, *_):
        pass


server = ThreadingHTTPServer(("127.0.0.1", 0), Sink)
context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(root / "ca.pem", root / "key.pem")
server.socket = context.wrap_socket(server.socket, server_side=True)
print(f"https://192.0.2.1:{server.server_port}", flush=True)
server.serve_forever()
