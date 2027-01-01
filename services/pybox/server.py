"""pybox: tiny sandboxed Python executor for webai.

Runs untrusted code from the chat in a fresh temp directory per request
with a timeout, then returns stdout/stderr plus every file the run wrote
(<= maxFiles, <= maxFileBytes each) as base64. Stdlib only; the scientific
stack (pandas, matplotlib, openpyxl, ...) is baked into the image.
"""

import base64
import http.server
import json
import mimetypes
import os
import shutil
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler

LISTEN = os.environ.get("PYBOX_LISTEN", ":8091")
MAX_BODY = int(os.environ.get("PYBOX_MAX_BODY", str(32 * 1024 * 1024)))
MAX_FILE_BYTES = int(os.environ.get("PYBOX_MAX_FILE_BYTES", str(10 * 1024 * 1024)))
MAX_FILES = int(os.environ.get("PYBOX_MAX_FILES", "5"))
MAX_CONCURRENCY = int(os.environ.get("PYBOX_MAX_CONCURRENCY", "4"))

_sem = threading.Semaphore(MAX_CONCURRENCY)


def _sha(data):
    import hashlib
    return hashlib.sha256(data).hexdigest()


def _run(code, files, timeout):
    workdir = tempfile.mkdtemp(prefix="pybox-")
    try:
        input_hashes = {}
        for f in files or []:
            name = os.path.basename(str(f.get("name", "file.bin")))
            if not name:
                continue
            data = f.get("data_b64") or ""
            try:
                raw = base64.b64decode(data, validate=False)
            except Exception:
                raw = b""
            input_hashes[name] = _sha(raw)
            with open(os.path.join(workdir, name), "wb") as fh:
                fh.write(raw)

        env = dict(os.environ)
        env["MPLBACKEND"] = "Agg"
        env["TMPDIR"] = workdir
        env["MPLCONFIGDIR"] = os.path.join(workdir, ".mpl")
        env.setdefault("PYTHONHASHSEED", "0")

        t0 = time.monotonic()
        try:
            proc = subprocess.run(
                [sys.executable, "-I", "-"],
                input=code.encode("utf-8"),
                cwd=workdir,
                env=env,
                capture_output=True,
                timeout=timeout,
            )
            stdout = proc.stdout.decode("utf-8", "replace")
            stderr = proc.stderr.decode("utf-8", "replace")
            exit_code = proc.returncode
        except subprocess.TimeoutExpired as exc:
            stdout = (exc.stdout or b"").decode("utf-8", "replace")
            stderr = (exc.stderr or b"").decode("utf-8", "replace")
            stderr += "\n[pybox] execution timed out"
            exit_code = 124
        except Exception as exc:
            # spawn failed (no python, bad args, ...): report it in-band so
            # the model gets a useful error instead of an opaque 500.
            return {
                "stdout": "",
                "stderr": "[pybox] execution failed: %s" % exc,
                "exit_code": 1,
                "files": [],
                "duration": 0.0,
            }

        # Collect everything the run wrote. A file we mounted as input only
        # counts as unchanged if its bytes are identical; a rewritten input
        # (e.g. load_workbook + save under the same name) counts as produced
        # so the chat gets a fresh download card for it.
        produced = []
        for root, _dirs, names in os.walk(workdir):
            for name in sorted(names):
                if name == ".py":
                    continue
                path = os.path.join(root, name)
                if os.path.getsize(path) > MAX_FILE_BYTES:
                    continue
                if len(produced) >= MAX_FILES:
                    break
                with open(path, "rb") as fh:
                    raw = fh.read()
                base = os.path.basename(name)
                if base in input_hashes and input_hashes[base] == _sha(raw):
                    continue
                rel = os.path.relpath(path, workdir)
                mime = mimetypes.guess_type(name)[0] or "application/octet-stream"
                produced.append(
                    {
                        "name": rel,
                        "mime": mime,
                        "data_b64": base64.b64encode(raw).decode("ascii"),
                    }
                )
        return {
            "stdout": stdout,
            "stderr": stderr,
            "exit_code": exit_code,
            "files": produced,
            "duration": round(time.monotonic() - t0, 3),
        }
    finally:
        shutil.rmtree(workdir, ignore_errors=True)


class Handler(BaseHTTPRequestHandler):
    server_version = "pybox/1.0"

    def log_message(self, fmt, *args):
        sys.stderr.write("%s %s\n" % (self.address_string(), fmt % args))

    def _json(self, status, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path.rstrip("/") in ("/live", "/healthz"):
            self._json(200, {"ok": True})
        else:
            self._json(404, {"error": "not found"})

    def do_POST(self):
        if self.path.rstrip("/") != "/exec":
            self._json(404, {"error": "not found"})
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
        except ValueError:
            length = 0
        if length <= 0 or length > MAX_BODY:
            self._json(400, {"error": "bad content length"})
            return
        try:
            req = json.loads(self.rfile.read(length))
        except Exception as exc:
            self._json(400, {"error": "bad json: %s" % exc})
            return

        code = req.get("code") or ""
        files = req.get("files") or []
        timeout = req.get("timeout") or 120
        try:
            timeout = max(1, min(int(timeout), 600))
        except (TypeError, ValueError):
            timeout = 120

        if not _sem.acquire(blocking=False):
            self._json(503, {"error": "pybox is busy"})
            return
        try:
            self._json(200, _run(code, files, timeout))
        except Exception as exc:
            # mount/collect failed: answer in-band so the model sees what
            # went wrong instead of an opaque 500.
            self._json(200, {
                "stdout": "",
                "stderr": "[pybox] setup failed: %s" % exc,
                "exit_code": 1,
                "files": [],
                "duration": 0.0,
            })
        finally:
            _sem.release()


class DualStackServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    """HTTPServer that listens on IPv4 and IPv6.

    ThreadingHTTPServer.bind_and_server binds a single address family, so a
    container or host resolving localhost to ::1 first would get connection
    resets while 127.0.0.1 works fine.
    """

    address_family = socket.AF_INET6

    def server_bind(self):
        # allow rebinding quickly after a restart
        self.socket.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        try:
            self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
        except OSError:
            pass
        super().server_bind()


def main():
    host, _, port = LISTEN.rpartition(":")
    host = host or ""
    httpd = DualStackServer((host, int(port or 8091)), Handler)
    sys.stderr.write("pybox listening on %s\n" % LISTEN)
    httpd.serve_forever()


if __name__ == "__main__":
    main()