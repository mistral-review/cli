#!/usr/bin/env python3
"""Local fixture server for the installer tests (tests/install/run.sh and
tests/install/run.ps1).

Serves a fake "GitHub Releases" layout from a fixture root directory, on
127.0.0.1 only, with no external network access:

  GET /api/repos/mistral-review/cli/releases/latest
      -> <root>/latest.json verbatim when present (used to test draft /
         prerelease refusals on the automatic path), otherwise
         {"tag_name": "v<contents of <root>/latest.txt>",
          "draft": false, "prerelease": false}
  GET /api/repos/mistral-review/cli/releases/tags/<tag>
      -> <root>/meta/<tag>.json verbatim (exact-tag release metadata for
         pin verification), 404 when absent
  GET /<scenario>/releases/download/v<version>/<file>
      -> <root>/<scenario>/v<version>/<file>   (404 when absent)

Usage:
  fixture_server.py --root DIR --port-file FILE

Binds an ephemeral port on 127.0.0.1 without any DNS resolution (see
FixtureHTTPServer below) and writes it to --port-file so the caller can
build http://127.0.0.1:<port> URLs. Standard library only.
"""

import argparse
import json
import os
import socketserver
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

API_LATEST_PATH = "/api/repos/mistral-review/cli/releases/latest"
API_TAGS_PREFIX = "/api/repos/mistral-review/cli/releases/tags/"
DOWNLOAD_MARKER = "/releases/download/"


class FixtureHandler(BaseHTTPRequestHandler):
    root = ""
    latest = ""

    def _send(self, code, body=b"", content_type="application/octet-stream"):
        self.send_response(code)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if body:
            self.wfile.write(body)

    def _serve_file(self, candidate):
        """Serve candidate when it is a file inside the fixture root."""
        root = os.path.realpath(self.root)
        resolved = os.path.realpath(candidate)
        if resolved.startswith(root + os.sep) and os.path.isfile(resolved):
            with open(resolved, "rb") as handle:
                self._send(200, handle.read(), "application/json")
            return True
        return False

    def do_GET(self):
        if self.path == API_LATEST_PATH:
            # Optional full override of the latest-release response, used to
            # test draft/prerelease refusals on the automatic path.
            if self._serve_file(os.path.join(self.root, "latest.json")):
                return
            body = json.dumps({
                "tag_name": "v" + self.latest,
                "draft": False,
                "prerelease": False,
            }).encode("utf-8")
            self._send(200, body, "application/json")
            return

        if self.path.startswith(API_TAGS_PREFIX):
            # Exact-tag release metadata for pin verification:
            # <root>/meta/<tag>.json, 404 when absent. The realpath check
            # refuses any tag that would escape the fixture root.
            tag = self.path[len(API_TAGS_PREFIX):]
            if self._serve_file(os.path.join(self.root, "meta", tag + ".json")):
                return
            self._send(404)
            return

        if DOWNLOAD_MARKER in self.path:
            scenario, _, rest = self.path.lstrip("/").partition(DOWNLOAD_MARKER)
            parts = [p for p in rest.split("/") if p not in ("", ".", "..")]
            candidate = os.path.realpath(os.path.join(self.root, scenario, *parts))
            root = os.path.realpath(self.root)
            if candidate.startswith(root + os.sep) and os.path.isfile(candidate):
                with open(candidate, "rb") as handle:
                    self._send(200, handle.read())
                return

        self._send(404)

    def log_message(self, *args):  # keep the test output quiet
        pass


class FixtureHTTPServer(ThreadingHTTPServer):
    """ThreadingHTTPServer that binds without any DNS resolution.

    HTTPServer.server_bind() derives self.server_name from socket.getfqdn(),
    a reverse DNS lookup on the bound address. That lookup can stall for
    tens of seconds on macOS (notably hosted CI runners), which made the
    installer suites time out waiting for this server. Bind through
    TCPServer.server_bind() directly and fill server_name/server_port from
    the bound socket address instead: no name resolution happens anywhere
    in the startup path, and the handler never uses server_name in
    responses.
    """

    def server_bind(self):
        socketserver.TCPServer.server_bind(self)
        host, port = self.server_address[:2]
        self.server_name = host
        self.server_port = port


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, help="fixture root directory")
    parser.add_argument("--port-file", required=True, help="file to write the bound port into")
    args = parser.parse_args()

    with open(os.path.join(args.root, "latest.txt"), encoding="utf-8") as handle:
        FixtureHandler.latest = handle.read().strip()
    FixtureHandler.root = os.path.abspath(args.root)

    server = FixtureHTTPServer(("127.0.0.1", 0), FixtureHandler)
    with open(args.port_file, "w", encoding="utf-8") as handle:
        handle.write(str(server.server_address[1]))
    server.serve_forever()


if __name__ == "__main__":
    main()
