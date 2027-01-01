#!/usr/bin/env python3
"""Bind tests for tests/install/fixture_server.py.

HTTPServer.server_bind() resolves the bound address with socket.getfqdn(),
a reverse DNS lookup that can stall for tens of seconds on macOS CI
runners. The installer suites (run.sh, run.ps1) start the fixture server
as a subprocess and wait for its port file, so any name resolution during
bind can hang them. FixtureHTTPServer must bind and serve with no DNS at
all; these tests simulate a stalling resolver to prove it.

Run directly (also invoked by tests/install/run.sh):

    python3 tests/install/test_fixture_server.py
"""

import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import fixture_server

HERE = os.path.dirname(os.path.abspath(__file__))
STARTUP_BUDGET_SECONDS = 10
STALL_SECONDS = 20


class FixtureServerBindTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = self.tmp.name
        with open(os.path.join(self.root, "latest.txt"), "w", encoding="utf-8") as handle:
            handle.write("1.2.4\n")
        fixture_server.FixtureHandler.root = self.root
        fixture_server.FixtureHandler.latest = "1.2.4"

    def start_server(self):
        server = fixture_server.FixtureHTTPServer(("127.0.0.1", 0), fixture_server.FixtureHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return server

    def fetch_latest(self, port):
        url = "http://127.0.0.1:%d%s" % (port, fixture_server.API_LATEST_PATH)
        with urllib.request.urlopen(url, timeout=5) as response:
            return json.loads(response.read().decode("utf-8"))

    def test_bind_and_serve_never_call_getfqdn(self):
        # A resolver that fails loudly: any getfqdn call during bind or
        # while serving turns into a test failure.
        def forbidden(name):
            raise AssertionError("socket.getfqdn(%r) was called" % (name,))

        original = socket.getfqdn
        socket.getfqdn = forbidden
        try:
            server = self.start_server()
            body = self.fetch_latest(server.server_address[1])
        finally:
            socket.getfqdn = original
        self.assertEqual(
            body,
            {"tag_name": "v1.2.4", "draft": False, "prerelease": False},
        )
        self.assertEqual(server.server_name, "127.0.0.1")
        self.assertEqual(server.server_port, server.server_address[1])

    def test_bind_and_serve_with_stalling_getfqdn(self):
        # Simulate the macOS CI stall: getfqdn blocks for STALL_SECONDS.
        # Binding and serving must complete well inside the startup budget.
        def stalling(name):
            time.sleep(STALL_SECONDS)
            return name

        original = socket.getfqdn
        socket.getfqdn = stalling
        try:
            started = time.monotonic()
            server = self.start_server()
            body = self.fetch_latest(server.server_address[1])
            elapsed = time.monotonic() - started
        finally:
            socket.getfqdn = original
        self.assertEqual(
            body,
            {"tag_name": "v1.2.4", "draft": False, "prerelease": False},
        )
        self.assertLess(
            elapsed,
            STARTUP_BUDGET_SECONDS,
            "bind/serve took %.1fs with a stalling getfqdn" % elapsed,
        )

    def test_subprocess_startup_with_stalling_getfqdn(self):
        # End to end, the way run.sh starts the server: a subprocess whose
        # socket.getfqdn stalls (injected through a sitecustomize.py on
        # PYTHONPATH) must still write its port file and answer requests
        # within the startup budget. The marker file proves the shim was
        # actually loaded, so the test cannot pass vacuously.
        with tempfile.TemporaryDirectory() as shim:
            marker = os.path.join(shim, "marker")
            with open(os.path.join(shim, "sitecustomize.py"), "w", encoding="utf-8") as handle:
                handle.write(
                    "import os, socket, time\n"
                    "def _stalling(name):\n"
                    "    time.sleep(%d)\n"
                    "    return name\n"
                    "socket.getfqdn = _stalling\n"
                    "with open(os.environ['FIXTURE_TEST_SHIM_MARKER'], 'w') as h:\n"
                    "    h.write('loaded')\n" % STALL_SECONDS
                )
            env = dict(os.environ)
            env["PYTHONPATH"] = shim + os.pathsep + env.get("PYTHONPATH", "")
            env["FIXTURE_TEST_SHIM_MARKER"] = marker
            port_file = os.path.join(self.root, "port")
            proc = subprocess.Popen(
                [
                    sys.executable,
                    os.path.join(HERE, "fixture_server.py"),
                    "--root", self.root,
                    "--port-file", port_file,
                ],
                env=env,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
            )
            try:
                deadline = time.monotonic() + STARTUP_BUDGET_SECONDS
                port = None
                while time.monotonic() < deadline:
                    if proc.poll() is not None:
                        output = proc.stdout.read().decode("utf-8", "replace")
                        self.fail(
                            "fixture server exited early (rc=%s):\n%s" % (proc.returncode, output)
                        )
                    if os.path.exists(port_file):
                        with open(port_file, encoding="utf-8") as handle:
                            content = handle.read().strip()
                        if content:
                            port = int(content)
                            break
                    time.sleep(0.05)
                self.assertIsNotNone(
                    port,
                    "port file not written within %ds with a stalling getfqdn"
                    % STARTUP_BUDGET_SECONDS,
                )
                self.assertTrue(
                    os.path.exists(marker),
                    "sitecustomize shim was not loaded: the stall was never injected",
                )
                self.assertEqual(
                    self.fetch_latest(port),
                    {"tag_name": "v1.2.4", "draft": False, "prerelease": False},
                )
            finally:
                proc.kill()
                proc.wait()
                proc.stdout.close()


class FixtureServerRoutesTest(unittest.TestCase):
    """Route tests for the release-metadata endpoints the installers use:
    the default latest response, the latest.json override, and exact-tag
    metadata with 404 when absent."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = self.tmp.name
        with open(os.path.join(self.root, "latest.txt"), "w", encoding="utf-8") as handle:
            handle.write("1.2.4\n")
        os.makedirs(os.path.join(self.root, "meta"))
        with open(os.path.join(self.root, "meta", "v1.2.3.json"), "w", encoding="utf-8") as handle:
            handle.write('{"tag_name": "v1.2.3", "draft": false, "prerelease": false}')
        with open(os.path.join(self.root, "meta", "v1.3.0-rc.1.json"), "w", encoding="utf-8") as handle:
            handle.write('{"tag_name": "v1.3.0-rc.1", "draft": false, "prerelease": true}')
        fixture_server.FixtureHandler.root = self.root
        fixture_server.FixtureHandler.latest = "1.2.4"

    def start_server(self):
        server = fixture_server.FixtureHTTPServer(("127.0.0.1", 0), fixture_server.FixtureHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return server

    def fetch(self, port, path):
        url = "http://127.0.0.1:%d%s" % (port, path)
        try:
            with urllib.request.urlopen(url, timeout=5) as response:
                return response.status, response.read().decode("utf-8")
        except urllib.error.HTTPError as error:
            return error.code, error.read().decode("utf-8")

    def test_latest_default_includes_stable_flags(self):
        server = self.start_server()
        status, body = self.fetch(server.server_address[1], fixture_server.API_LATEST_PATH)
        self.assertEqual(status, 200)
        self.assertEqual(
            json.loads(body),
            {"tag_name": "v1.2.4", "draft": False, "prerelease": False},
        )

    def test_latest_override_served_verbatim(self):
        with open(os.path.join(self.root, "latest.json"), "w", encoding="utf-8") as handle:
            handle.write('{"tag_name": "v9.9.9-rc.1", "draft": false, "prerelease": true}')
        server = self.start_server()
        status, body = self.fetch(server.server_address[1], fixture_server.API_LATEST_PATH)
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body)["prerelease"], True)
        self.assertEqual(json.loads(body)["tag_name"], "v9.9.9-rc.1")

    def test_tag_metadata_served_and_absent_tag_404(self):
        server = self.start_server()
        port = server.server_address[1]
        status, body = self.fetch(port, fixture_server.API_TAGS_PREFIX + "v1.2.3")
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body)["tag_name"], "v1.2.3")
        self.assertEqual(json.loads(body)["prerelease"], False)
        status, body = self.fetch(port, fixture_server.API_TAGS_PREFIX + "v1.3.0-rc.1")
        self.assertEqual(status, 200)
        self.assertEqual(json.loads(body)["prerelease"], True)
        status, _ = self.fetch(port, fixture_server.API_TAGS_PREFIX + "v9.9.9")
        self.assertEqual(status, 404)

    def test_tag_metadata_refuses_root_escape(self):
        server = self.start_server()
        port = server.server_address[1]
        status, _ = self.fetch(port, fixture_server.API_TAGS_PREFIX + "..%2F..%2Fetc%2Fpasswd")
        self.assertEqual(status, 404)
        status, _ = self.fetch(port, fixture_server.API_TAGS_PREFIX + "../latest")
        self.assertEqual(status, 404)


if __name__ == "__main__":
    unittest.main(verbosity=2)
