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
	"syscall"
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
	history := filepath.Join(s.dir.Name(), "session.json")
	f, err := os.CreateTemp(s.dir.Name(), "context-*.json")
	if err != nil {
		return "", err
	}
	view := f.Name()
	defer os.Remove(view)
	err = json.NewEncoder(f).Encode(s.View)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", err
	}

	cmd := exec.CommandContext(parent, "bash", "--noprofile", "--norc", "-c", command)
	cmd.Dir = s.Work
	for _, env := range cmd.Environ() {
		if !strings.HasPrefix(env, "AIW_API_KEY=") {
			cmd.Env = append(cmd.Env, env)
		}
	}
	cmd.Env = append(cmd.Env, "AIW_HISTORY="+history, "AIW_CONTEXT="+view)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	var out capture
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	if parent.Err() != nil {
		return "", parent.Err()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return "", err
	}
	body := out.buf.String()
	if out.truncated {
		body += "\n[truncated]"
	}
	result := fmt.Sprintf("exit %d\n%s", cmd.ProcessState.ExitCode(), body)
	if !s.readView(view) {
		result += "\n[invalid context edit; previous selection kept]"
	}
	return result, nil
}

func (s *session) readView(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxContext+1))
	next := selection{From: -1}
	if err != nil || len(raw) > maxContext || decode(raw, &next) != nil || !next.valid(len(s.Turns)) {
		return false
	}
	s.View = next
	return true
}
