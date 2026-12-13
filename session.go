package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

type turn struct {
	User    string    `json:"user"`
	Replies []message `json:"replies"`
	Partial string    `json:"partial,omitempty"`
}

type session struct {
	dir     *os.File
	Context []message
	Work    string
	Turns   []turn
	Meter   meter
}

var sessionName = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

func locations() (base, work string, err error) {
	work, err = os.Getwd()
	if err != nil {
		return "", "", err
	}
	work, err = filepath.EvalSymlinks(work)
	if err != nil {
		return "", "", err
	}
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "", "", errors.New("set HOME to an absolute path")
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "aiw"), work, nil
}

func sessionPath(base, name string) (string, error) {
	if !sessionName.MatchString(name) {
		return "", errors.New("invalid session name")
	}
	path := filepath.Join(base, name)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	if err == nil && (!info.IsDir() || info.Mode().Perm()&0077 != 0) {
		return "", errors.New("expected a private session directory")
	}
	return path, err
}

// Reading history neither takes the writer lock nor creates a session.
func history(path, work string) (*session, error) {
	raw, err := os.ReadFile(filepath.Join(path, "session.json"))
	if err != nil {
		return nil, err
	}
	var s session
	if json.Unmarshal(raw, &s) != nil || s.Work != work || len(s.Turns) == 0 {
		return nil, errors.New("unreadable session or different project")
	}
	return &s, nil
}

func sessions(name string) error {
	base, work, err := locations()
	if err != nil {
		return err
	}
	out := json.NewEncoder(os.Stdout)
	if name != "" {
		path, err := sessionPath(base, name)
		if err != nil {
			return err
		}
		s, err := history(path, work)
		if os.IsNotExist(err) {
			return out.Encode([]turn{})
		}
		if err != nil {
			return err
		}
		return out.Encode(s.Turns)
	}
	entries, err := os.ReadDir(base)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	type summary struct {
		ID     string `json:"id"`
		Prompt string `json:"prompt"`
	}
	list := []summary{}
	for _, e := range entries {
		path, err := sessionPath(base, e.Name())
		if err != nil {
			continue
		}
		// Decode only the project and the first prompt, skipping replies and context.
		var head struct {
			Work  string
			Turns [1]struct{ User string }
		}
		raw, err := os.ReadFile(filepath.Join(path, "session.json"))
		if err != nil || json.Unmarshal(raw, &head) != nil || head.Work != work {
			continue
		}
		line, _, _ := strings.Cut(strings.TrimSpace(head.Turns[0].User), "\n")
		if line != "" {
			list = append(list, summary{e.Name(), line})
		}
	}
	return out.Encode(list)
}

func openSession(name string) (*session, error) {
	if name == "" {
		name = rand.Text()[:12]
	}
	base, work, err := locations()
	if err != nil {
		return nil, err
	}
	path, err := sessionPath(base, name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, errors.New("session is busy")
	}
	s, err := history(path, work)
	if os.IsNotExist(err) {
		return &session{dir: dir, Work: work}, nil
	}
	if err == nil && (s.Context == nil || !validMessages(s.Context)) {
		err = errors.New("invalid or missing session context")
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	s.dir = dir
	return s, nil
}

// A crash must not truncate the last complete checkpoint.
func (s *session) save() error {
	path := filepath.Join(s.dir.Name(), "session.json")
	tmp, err := os.CreateTemp(filepath.Dir(path), ".save-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(s)
	if err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
