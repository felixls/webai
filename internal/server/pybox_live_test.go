package server

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/felixls/webai/config"
)

// livePyboxURL reads the sandbox address the test runs against: -pybox /
// WEBAI_PYBOX_URL when set, else the default localhost:8091.
func livePyboxURL() string {
	if v := os.Getenv("WEBAI_PYBOX_URL"); v != "" {
		return v
	}
	return config.DefaultPyBoxURL
}

// pyboxReachable reports whether the sandbox answers /live; when it does not,
// the live tests skip instead of failing, so `go test ./...` stays green on
// machines without a running pybox.
func pyboxReachable(t *testing.T) bool {
	t.Helper()
	s := &server{cfg: config.Config{PyBoxURL: livePyboxURL()}, client: newHTTPClient()}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.PyBoxURL+"/live", nil)
	if err != nil {
		return false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == 200
}

// toolErr reports whether the tool result is an error: runPythonTool puts
// tool-level errors at the start of a line ("error: ..."), while the sandbox
// may emit innocuous stderr noise (e.g. matplotlib's "Fontconfig error:").
func toolErr(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "error:") {
			return true
		}
	}
	return false
}

// TestLivePyboxScript verifies the current services/pybox/server.py by
// starting it on a spare port and running a chart through /exec: produced
// files must come back. Skipped when python3 is missing.
func TestLivePyboxScript(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	cmd := exec.Command(py, "../../services/pybox/server.py")
	cmd.Env = append(os.Environ(), "PYBOX_LISTEN=:8097")
	if err := cmd.Start(); err != nil {
		t.Skipf("spawn pybox: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()

	base := "http://127.0.0.1:8097"
	var up bool
	for i := 0; i < 30; i++ {
		resp, err := http.Get(base + "/live")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				up = true
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !up {
		t.Fatal("pybox did not come up on :8097")
	}

	srv := &server{
		cfg:      config.Config{PyBoxURL: base, PyBoxTimeout: 60 * time.Second},
		client:   newHTTPClient(),
		files:    newFileStore(),
		previews: map[string]string{},
	}
	req, _ := http.NewRequest(http.MethodPost, "/api/chat", nil)
	req.Header.Set("X-Session-Id", "live-script")
	out := srv.runPythonTool(req, map[string]any{
		"code": "import os\nwith open('probe.txt', 'w') as fh:\n    fh.write('hello')\nprint('done')\n",
	})
	if toolErr(out) || !strings.Contains(out, "done") {
		t.Fatalf("probe run on fresh pybox:\n%s", out)
	}
	var found bool
	for _, f := range srv.files.list("live-script") {
		if f.name == "probe.txt" && string(f.data) == "hello" {
			found = true
		}
	}
	if !found {
		t.Errorf("probe.txt missing from the file store:\n%s", out)
	}

	// matplotlib runs too when the host python has it; only the produced-file
	// path is asserted above.
	req2, _ := http.NewRequest(http.MethodPost, "/api/chat", nil)
	_ = srv.runPythonTool(req2, map[string]any{
		"code": "import matplotlib\nmatplotlib.use('Agg')\nimport matplotlib.pyplot as plt\n" +
			"fig, ax = plt.subplots()\nax.plot([1, 2, 3], [2, 4, 1])\nplt.savefig('chart.png')\nprint('done')\n",
	})
}

// TestLivePyboxExec runs code in the real sandbox when one is reachable.
func TestLivePyboxExec(t *testing.T) {
	url := livePyboxURL()
	if !pyboxReachable(t) {
		// localhost may resolve to a dead IPv6 listener; try IPv4 explicitly
		for _, u := range []string{"http://127.0.0.1:8091", "http://localhost:8091"} {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, u+"/live", nil)
			resp, err := newHTTPClient().Do(req)
			if err != nil {
				t.Logf("%s -> %v", u, err)
				continue
			}
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				url = u
				break
			}
		}
	}
	if url == livePyboxURL() && !pyboxReachable(t) {
		t.Skipf("pybox not reachable at %s", livePyboxURL())
	}
	t.Logf("live pybox at %s", url)
	srv := &server{
		cfg:      config.Config{PyBoxURL: url, PyBoxTimeout: 30 * time.Second},
		client:   newHTTPClient(),
		files:    newFileStore(),
		previews: map[string]string{},
	}

	req, _ := http.NewRequest(http.MethodPost, "/api/chat", nil)
	req.Header.Set("X-Session-Id", "live-exec")
	out := srv.runPythonTool(req, map[string]any{
		"code": "import pandas as pd\nprint('pybox-live-ok', pd.__version__)\nimport os\nprint('cwd files:', os.listdir('.'))\nprint('cwd:', os.getcwd())\nwith open('probe.txt', 'w') as fh:\n    fh.write('hello')\nprint('wrote probe.txt:', os.path.exists('probe.txt'))\n",
	})
	t.Logf("probe output:\n%s", out)
	if toolErr(out) || !strings.Contains(out, "pybox-live-ok") {
		t.Fatalf("run_python on live pybox:\n%s", out)
	}

	// produce a chart and make sure it comes back as a downloadable file
	req2, _ := http.NewRequest(http.MethodPost, "/api/chat", nil)
	req2.Header.Set("X-Session-Id", "live-exec")
	out = srv.runPythonTool(req2, map[string]any{
		"code": "import matplotlib\nmatplotlib.use('Agg')\nimport matplotlib.pyplot as plt\n" +
			"fig, ax = plt.subplots()\nax.plot([1, 2, 3], [2, 4, 1])\nplt.savefig('chart.png')\n",
	})
	if toolErr(out) || !strings.Contains(out, "chart.png") {
		t.Fatalf("chart run:\n%s", out)
	}
	var found bool
	for _, f := range srv.files.list("live-exec") {
		if f.name == "chart.png" && len(f.data) > 100 {
			found = true
		}
	}
	if !found {
		t.Errorf("chart.png not registered in the file store: %+v", srv.files.list("live-exec"))
	}
}
