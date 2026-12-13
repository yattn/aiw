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
	var out capture
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	if parent.Err() != nil {
		return "", nil, parent.Err()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return "", nil, err
	}
	body := out.buf.String()
	if out.truncated {
		body += "\n[truncated]"
	}
	result := fmt.Sprintf("exit %d\n%s", cmd.ProcessState.ExitCode(), body)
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

// Tool calls and their results must travel together in Chat Completions.
func validMessages(messages []message) bool {
	for i := 0; i < len(messages); i++ {
		m := messages[i]
		if m.ID != "" {
			return false
		}
		switch m.Role {
		case "system", "developer", "user":
			if len(m.Calls) != 0 {
				return false
			}
		case "assistant":
			if _, err := commands(m); err != nil {
				return false
			}
			for _, c := range m.Calls {
				i++
				if i >= len(messages) || messages[i].Role != "tool" || messages[i].ID != c.ID || len(messages[i].Calls) != 0 {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}
