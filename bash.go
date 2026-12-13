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

func decode(p []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(p))
	d.DisallowUnknownFields()
	if !utf8.Valid(p) || d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid JSON")
	}
	return nil
}

func command(c call) (string, error) {
	if c.Function.Name != "bash" {
		return "", errors.New("unknown tool")
	}
	var args struct{ Command string }
	if decode([]byte(c.Function.Arguments), &args) != nil || strings.TrimSpace(args.Command) == "" || strings.ContainsRune(args.Command, 0) {
		return "", errors.New("invalid bash arguments: expected a nonempty command string")
	}
	return args.Command, nil
}

func (s *session) bash(parent context.Context, command string, memory []message) (string, []message, error) {
	history := filepath.Join(s.dir.Name(), "session.json")
	f, err := os.CreateTemp(s.dir.Name(), "context-*.json")
	if err != nil {
		return "", nil, err
	}
	view := f.Name()
	defer os.Remove(view)
	err = json.NewEncoder(f).Encode(memory)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", nil, err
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
	out, err := cmd.CombinedOutput()
	if parent.Err() != nil {
		return "", nil, parent.Err()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return "", nil, err
	}
	result := fmt.Sprintf("exit %d\n%s", cmd.ProcessState.ExitCode(), out)
	edited, err := readContext(view)
	if err != nil {
		result += "\n[invalid context edit; previous context kept]"
		edited = memory
	}
	return result, edited, nil
}

func readContext(path string) ([]message, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular context file")
	}
	raw, err := io.ReadAll(f)
	var messages []message
	if err != nil || decode(raw, &messages) != nil || messages == nil || !validMessages(messages) {
		return nil, errors.New("invalid context in " + path)
	}
	return messages, nil
}

// Check the protocol envelope independently of execution arguments.
func callIDs(calls []call) (map[string]bool, bool) {
	ids := make(map[string]bool, len(calls))
	for _, c := range calls {
		if c.ID == "" || ids[c.ID] || c.Type != "function" || c.Function.Name == "" {
			return nil, false
		}
		ids[c.ID] = true
	}
	return ids, true
}

func validMessages(messages []message) bool {
	var pending map[string]bool
	for _, m := range messages {
		if len(pending) > 0 {
			if m.Role != "tool" || !pending[m.ID] || len(m.Calls) != 0 {
				return false
			}
			delete(pending, m.ID)
			continue
		}
		if m.ID != "" {
			return false
		}
		switch m.Role {
		case "system", "developer", "user":
			if len(m.Calls) != 0 {
				return false
			}
		case "assistant":
			var ok bool
			if pending, ok = callIDs(m.Calls); !ok {
				return false
			}
		default:
			return false
		}
	}
	return len(pending) == 0
}
