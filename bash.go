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

const resultPrefix = "AIW/1\n"

// Keep draining pipes after reaching the model's output limit.
type capture struct {
	buf       bytes.Buffer
	truncated bool
}

func (b *capture) Write(p []byte) (int, error) {
	n := min(len(p), (64<<10)+len(resultPrefix)-b.buf.Len())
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
	path := os.Getenv("AIW_EXECUTOR")
	if !filepath.IsAbs(path) || within(s.project, path) {
		return "", errors.New("set AIW_EXECUTOR to a trusted absolute path outside the project")
	}
	real, err := filepath.EvalSymlinks(path)
	info, statErr := os.Lstat(path)
	if err != nil || real != path || statErr != nil || !info.Mode().IsRegular() || info.Mode()&0022 != 0 {
		return "", errors.New("AIW_EXECUTOR must be a canonical file not writable by group or others")
	}
	if !utf8.ValidString(s.project) || !utf8.ValidString(s.dir.Name()) {
		return "", errors.New("executor paths must be UTF-8")
	}
	history := filepath.Join(s.dir.Name(), "session.json")
	view := filepath.Join(s.dir.Name(), "context.json")
	if err := writeJSON(view, s.View); err != nil {
		return "", err
	}
	defer os.Remove(view)

	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	request, _ := json.Marshal(map[string]string{
		"project": s.project, "history": history, "context": view, "command": command,
	})
	cmd := exec.CommandContext(ctx, path, "--aiw-bash-v1")
	cmd.Stdin = bytes.NewReader(request)
	cmd.Dir = "/"
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 2 * time.Second
	var out capture
	cmd.Stdout = &out
	err = cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	body, ok := strings.CutPrefix(out.buf.String(), resultPrefix)
	var exit *exec.ExitError
	if !ok || err != nil && (!errors.As(err, &exit) || !exit.Exited()) {
		return "", errors.New("AIW_EXECUTOR failed or returned no Bash result")
	}
	if out.truncated {
		body += "\n[truncated]"
	}
	result := fmt.Sprintf("exit %d\n%s", cmd.ProcessState.ExitCode(), body)
	f, err := os.Open(view)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// A byte of notes can take six bytes as a JSON escape. Include the fields and index.
	const maxView = 6*maxNotes + 64
	raw, err := io.ReadAll(io.LimitReader(f, maxView+1))
	next := selection{From: -1}
	if err != nil || len(raw) > maxView || decode(raw, &next) != nil || !next.valid(len(s.Turns)) {
		result += "\n[invalid context edit; previous selection kept]"
	} else {
		s.View = next
	}
	return result, nil
}
