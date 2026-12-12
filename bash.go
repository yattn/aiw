package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// Keep draining pipes after reaching the model's output limit.
type capture struct {
	buf       bytes.Buffer
	truncated bool
}

func (b *capture) Write(p []byte) (int, error) {
	n := min(len(p), 64<<10-b.buf.Len())
	b.truncated = b.truncated || n < len(p)
	b.buf.Write(p[:n])
	return len(p), nil
}

func decode(p []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(p))
	d.DisallowUnknownFields()
	if !utf8.Valid(p) || d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid JSON")
	}
	return nil
}

func commands(reply message) ([]string, error) {
	var result []string
	seen := map[string]bool{}
	for _, c := range reply.Calls {
		var args struct{ Command string }
		if c.ID == "" || seen[c.ID] || c.Type != "function" || c.Function.Name != "bash" ||
			decode([]byte(c.Function.Arguments), &args) != nil || strings.TrimSpace(args.Command) == "" ||
			strings.ContainsRune(args.Command, 0) {
			return nil, errors.New("invalid bash call")
		}
		seen[c.ID] = true
		result = append(result, args.Command)
	}
	return result, nil
}

func (s *session) bash(parent context.Context, command string) (string, error) {
	// The session lock keeps these projections private to one command.
	history := filepath.Join(s.dir.Name(), "history.json")
	view := filepath.Join(s.dir.Name(), "context.json")
	if err := writeJSON(history, s.Turns); err != nil {
		return "", err
	}
	defer os.Remove(history)
	if err := writeJSON(view, s.View); err != nil {
		return "", err
	}
	defer os.Remove(view)

	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	const bwrap = "/usr/bin/bwrap"
	common := []string{
		"--die-with-parent", "--new-session", "--unshare-pid", "--unshare-ipc", "--unshare-uts",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib",
		"--symlink", "usr/lib64", "/lib64", "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
	}
	// Some hosts block loopback setup. Probe without user data; never retry a command.
	args := append([]string{bwrap, "--unshare-user", "--unshare-net"}, common...)
	probe := exec.CommandContext(ctx, args[0], append(args[1:], "--", "/usr/bin/true")...)
	probe.Env = []string{}
	if probe.Run() != nil {
		args = append([]string{"/usr/bin/unshare", "--user", "--map-current-user", "--net", "--", bwrap}, common...)
	}
	args = append(args,
		"--bind", s.Work, "/work", "--ro-bind", history, "/aiw/history.json", "--bind", view, "/aiw/context.json",
		"--chdir", "/work", "--", "/bin/bash", "--noprofile", "--norc", "-c", command)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp", "LANG=C.UTF-8"}
	cmd.WaitDelay = 2 * time.Second
	var out capture
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && (cmd.ProcessState == nil || strings.HasPrefix(out.buf.String(), "bwrap:") || strings.HasPrefix(out.buf.String(), "unshare:")) {
		return "", errors.New("sandbox unavailable (need bubblewrap and user namespaces)")
	}
	if out.truncated {
		out.buf.WriteString("\n[truncated]")
	}
	result := fmt.Sprintf("exit %d\n%s", cmd.ProcessState.ExitCode(), out.buf.String())
	f, err := os.Open(view)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	next := selection{From: -1}
	if err != nil || len(raw) > 65536 || decode(raw, &next) != nil || !next.valid(len(s.Turns)) {
		result += "\n[invalid context edit; previous selection kept]"
	} else {
		s.View = next
	}
	return result, nil
}
