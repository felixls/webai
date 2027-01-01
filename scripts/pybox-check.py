"""Verify the current services/pybox/server.py collects produced files.

Starts the server on :8092, runs a chart script through /exec and asserts
the produced PNG comes back. Run: python3 scripts/pybox-check.py
"""
import json
import os
import subprocess
import sys
import time
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SERVER = os.path.join(ROOT, "services", "pybox", "server.py")

proc = subprocess.Popen(
    [sys.executable, SERVER],
    env=dict(os.environ, PYBOX_LISTEN=":8092"),
    stdout=subprocess.PIPE,
    stderr=subprocess.STDOUT,
)
time.sleep(1.0)
try:
    code = (
        "import matplotlib\n"
        "matplotlib.use('Agg')\n"
        "import matplotlib.pyplot as plt\n"
        "fig, ax = plt.subplots()\n"
        "ax.plot([1, 2, 3], [2, 4, 1])\n"
        "plt.savefig('chart.png')\n"
        "print('done')\n"
    )
    body = json.dumps({"code": code, "timeout": 30}).encode()
    req = urllib.request.Request(
        "http://127.0.0.1:8092/exec",
        data=body,
        headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=40) as resp:
        out = json.loads(resp.read())
    files = out.get("files") or []
    print("exit_code:", out.get("exit_code"))
    print("stdout:", (out.get("stdout") or "").strip())
    print("stderr:", (out.get("stderr") or "").strip()[:300])
    print("files:", [(f["name"], f["mime"], len(f["data_b64"])) for f in files])
    ok = out.get("exit_code") == 0 and any(f["name"] == "chart.png" for f in files)
    print("RESULT:", "PASS" if ok else "FAIL")
    sys.exit(0 if ok else 1)
finally:
    proc.terminate()
    try:
        proc.wait(timeout=3)
    except subprocess.TimeoutExpired:
        proc.kill()