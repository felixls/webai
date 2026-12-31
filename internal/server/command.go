package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// The command backend (WEBAI_CMD / -cmd) is the alternative to the HTTP
// engine: an external harness (the pi harness, the devin CLI, ...) wrapped
// in a small script that takes an OpenAI-style request as JSON on stdin and
// prints markdown on stdout. The browser needs no changes: the markdown is
// re-streamed to it as OpenAI SSE delta events.
//
// stdin:  {"model": "...", "messages": [{"role": "...", "content": "..."}]}
// stdout: markdown, streamed line by line.
// stderr: kept for the error message only.

// cmdModelName is the single model the picker shows when the command backend
// is active; wrappers receive it in the model field and may treat it as
// "use your own default".
const cmdModelName = "harness"

// runCommand runs cmdLine via `sh -c`, sends the payload as JSON on stdin and
// streams the command's stdout through onLine (one call per output line,
// without the newline). It returns everything the command printed.
func runCommand(ctx context.Context, cmdLine string, payload any, onLine func(string)) (string, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode request: %w", err)
	}

	cmd := exec.CommandContext(ctx, "sh", "-c", cmdLine) //nolint:gosec // command line comes from WEBAI_CMD
	cmd.Stdin = bytes.NewReader(data)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start %q: %w", cmdLine, err)
	}

	var sb strings.Builder
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) //nolint:mnd // allow long lines
	for scanner.Scan() {
		line := scanner.Text()
		sb.WriteString(line)
		sb.WriteString("\n")
		if onLine != nil {
			onLine(line)
		}
	}
	if err := scanner.Err(); err != nil {
		return sb.String(), fmt.Errorf("read output: %w", err)
	}

	if err := cmd.Wait(); err != nil {
		return sb.String(), fmt.Errorf("%q: %w (%s)", cmdLine, err, tailLine(stderr.String()))
	}
	return sb.String(), nil
}

// tailLine collapses s to its last non-empty line for error messages.
func tailLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] != "" {
			return lines[i]
		}
	}
	return "no output"
}
