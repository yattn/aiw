package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a protocol fixture. Never evaluate commands here.
func TestMain(m *testing.M) {
	if len(os.Args) != 2 || os.Args[1] != "--aiw-bash-v1" {
		os.Exit(m.Run())
	}
	var q map[string]string
	cwd, _ := os.Getwd()
	if cwd != "/" || len(os.Environ()) != 0 || json.NewDecoder(os.Stdin).Decode(&q) != nil ||
		len(q) != 4 || !filepath.IsAbs(q["project"]) || !filepath.IsAbs(q["history"]) ||
		q["context"] != filepath.Join(filepath.Dir(q["history"]), "context.json") {
		os.Exit(1)
	}
	history, err := os.ReadFile(q["history"])
	if err != nil || !bytes.Contains(history, []byte("interrupted;")) && !bytes.Contains(history, []byte("complete")) {
		os.Exit(1)
	}
	fmt.Fprint(os.Stderr, "executor diagnostic")
	fmt.Print("AIW/1\n")
	switch q["command"] {
	case "echo hello":
		fmt.Println("hello")
	case "echo vim-tool":
		fmt.Println("vim-tool")
	case "select":
		if os.WriteFile(q["context"], []byte(`{"from":1,"notes":"summary"}`), 0600) != nil {
			os.Exit(1)
		}
		fmt.Println("saved")
	case "invalid":
		if os.WriteFile(q["context"], []byte(`{"from":9}`), 0600) != nil {
			os.Exit(1)
		}
		os.Exit(7)
	case "pause":
		if os.WriteFile(filepath.Join(q["project"], "signal"), nil, 0600) != nil {
			os.Exit(1)
		}
		time.Sleep(10 * time.Second)
	case "history":
		if !bytes.Contains(history, []byte("complete")) {
			os.Exit(1)
		}
	default:
		os.Exit(1)
	}
	os.Exit(0)
}

func fixture(t *testing.T, respond func(http.ResponseWriter, *http.Request, []message)) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var q struct {
			Model    string
			Stream   bool
			Tools    []call
			Messages []message
		}
		if err != nil || json.Unmarshal(raw, &q) != nil || !q.Stream || q.Model != "test" || r.Method != "POST" ||
			len(q.Tools) != 1 || q.Tools[0].Function.Name != "bash" || len(q.Messages) < 2 ||
			r.Header.Get("Authorization") != "Bearer private-fixture" || bytes.Contains(raw, []byte("private-fixture")) {
			t.Error("bad model request")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		respond(w, r, q.Messages)
	}))
	t.Cleanup(srv.Close)
	executor, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A group-writable build (umask 002) isn't a trusted executor.
	data, err := os.ReadFile(executor)
	if err != nil {
		t.Fatal(err)
	}
	executor = filepath.Join(t.TempDir(), "executor")
	if err := os.WriteFile(executor, data, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AIW_EXECUTOR", executor)
	t.Setenv("AIW_MODEL", "test")
	t.Setenv("AIW_ENDPOINT", srv.URL)
	t.Setenv("AIW_API_KEY", "private-fixture")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
}

func bashReply(w io.Writer, command string) {
	args, _ := json.Marshal(map[string]string{"command": command})
	fmt.Fprintln(w, `data: {"usage":null,"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"bash","arguments":"{"}}]}}]}`)
	fragment, _ := json.Marshal(string(args[1:]))
	fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":%s}}]},"finish_reason":"tool_calls"}]}`+"\n", fragment)
	fmt.Fprintln(w, `data: {"choices":[],"usage":{"total_tokens":12,"cost":0.002}}`)
	fmt.Fprintln(w, "data: [DONE]")
}

const done = `data: {"choices":[{"delta":{"content":"complete"},"finish_reason":"stop"}]}
data: [DONE]
`

func TestLoop(t *testing.T) {
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		last := msg[len(msg)-1]
		switch last.Content {
		case "create":
			bashReply(w, "echo hello")
		case "resume":
			if len(msg) != 6 || msg[1].Content != "create" {
				t.Error("history missing")
			}
			bashReply(w, "select")
		case "exit 0\nsaved\n":
			if len(msg) != 5 || msg[1].Content != "summary" || msg[2].Content != "resume" ||
				!strings.Contains(msg[0].Content, "12 tokens") {
				t.Errorf("wrong selection: %+v", msg)
			}
			bashReply(w, "invalid")
		case "exit 7\n\n[invalid context edit; previous selection kept]", "exit 0\nhello\n":
			if last.Role != "tool" || last.ID != "a" {
				t.Error("missing tool id")
			}
			fmt.Fprint(w, done)
		default:
			t.Errorf("unexpected message: %v", last)
			w.WriteHeader(400)
		}
	})
	for _, prompt := range []string{"create", "resume"} {
		var output strings.Builder
		err := execute(t.Context(), "trial", prompt, func(string) {}, func(s string) { output.WriteString(s) })
		if err != nil || !strings.Contains(output.String(), "12 tokens, cost 0.002") || !strings.Contains(output.String(), "complete\n[usage unknown; elapsed ") {
			t.Fatalf("%v: %s", err, &output)
		}
	}
	s, err := openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	if s.View.From != 1 || s.View.Notes != "summary" || len(s.Turns) != 2 {
		t.Fatal(s.View)
	}
	if _, err := openSession("trial"); err == nil {
		t.Fatal("concurrent writer")
	}
	path := filepath.Join(s.dir.Name(), "session.json")
	// Reopen a previous-format checkpoint with notes whose JSON exceeds 64 KiB.
	s.Work = s.project
	notes := strings.Repeat("<b></b>", 4200)
	s.View.Notes = notes
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s.dir.Close()
	s, err = openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	output, err := s.bash(t.Context(), "history")
	if err != nil || output != "exit 0\n" || s.View.Notes != notes {
		t.Fatalf("bad history or context: %v %s", err, output)
	}
	valid := os.Getenv("AIW_EXECUTOR")
	alias := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(valid, alias); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(s.project, "local")
	if err := os.Link(valid, local); err != nil {
		t.Fatal(err)
	}
	for _, executor := range []string{"", "relative", valid + ".missing", local, alias, "/usr/bin/true"} {
		t.Setenv("AIW_EXECUTOR", executor)
		if _, err := s.bash(t.Context(), "echo hello"); err == nil {
			t.Fatalf("accepted invalid executor %q", executor)
		}
	}
	t.Setenv("AIW_EXECUTOR", valid)
	if err := os.Chmod(valid, 0720); err != nil {
		t.Fatal(err)
	}
	if _, err := s.bash(t.Context(), "echo hello"); err == nil {
		t.Fatal("ran a group-writable executor")
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("private-fixture")) || bytes.Contains(raw, []byte(s.project)) {
		t.Fatal("session read or host data leak")
	}
	s.dir.Close()
	for _, bad := range [][]byte{raw[:len(raw)/2], bytes.Replace(raw, []byte(`"from":1`), []byte(`"from":null`), 1)} {
		if err := os.WriteFile(path, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := openSession("trial"); err == nil {
			t.Fatal("accepted corrupt session")
		}
	}
	if _, err := openSession("../escape"); err == nil {
		t.Fatal("invalid session name")
	}
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(s.project, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	if _, err := openSession("other"); err == nil {
		t.Fatal("accepted home as project")
	}
}

func TestInterruptedBash(t *testing.T) {
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		if msg[len(msg)-1].Content == "again" {
			if len(msg) != 5 || msg[3].ID != "a" || !strings.HasPrefix(msg[3].Content, "interrupted;") {
				t.Error("missing checkpoint")
			}
			fmt.Fprint(w, done)
			return
		}
		bashReply(w, "pause")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	run := func(ctx context.Context, p string) error {
		return execute(ctx, "test", p, func(string) {}, func(string) {})
	}
	go func() { result <- run(ctx, "start") }()
	for {
		if _, err := os.Stat("signal"); err == nil {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("bash did not start: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := run(t.Context(), "again"); err != nil {
		t.Fatal(err)
	}
}

func TestFailures(t *testing.T) {
	var b strings.Builder
	bashReply(&b, "echo test")
	for _, raw := range []string{
		strings.Split(b.String(), "data: [DONE]")[0],
		strings.ReplaceAll(b.String(), `:"tool_calls"`, `:"length"`),
		strings.ReplaceAll(b.String(), `"index":0`, `"index":-1`),
		"data: {bad}\n", "data: [DONE]\n",
	} {
		if _, _, err := stream(strings.NewReader(raw), func(string) {}); err == nil {
			t.Fatal("accepted incomplete stream")
		}
	}
	bad, _, err := stream(strings.NewReader(strings.Replace(b.String(), `"bash"`, `"unknown"`, 1)), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commands(bad); err == nil {
		t.Fatal("accepted unknown command")
	}
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"private-fixture"}}`)
	})
	err = execute(t.Context(), "", "request", func(string) {}, func(string) {})
	if err == nil || !strings.HasPrefix(err.Error(), "context limit") || strings.Contains(err.Error(), "private-fixture") {
		t.Fatal(err)
	}
	t.Setenv("AIW_ENDPOINT", "http://example.com")
	if _, err := config(); err == nil {
		t.Fatal("accepted insecure endpoint")
	}
	var output capture
	output.Write(make([]byte, 1<<20))
	if !output.truncated || output.buf.Len() != (64<<10)+len(resultPrefix) {
		t.Fatal("unbounded command output")
	}
}

func TestVim(t *testing.T) {
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "aiw"), ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %s: %v", out, err)
	}
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		last := msg[len(msg)-1]
		switch last.Content {
		case "first\nsecond":
			bashReply(w, "echo vim-tool")
		case "exit 0\nvim-tool\n":
			fmt.Fprint(w, done)
		case "cancel":
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(6 * time.Second):
				t.Error("request not cancelled")
			}
		case "selected":
			if len(msg) != 7 || msg[1].Content != "first\nsecond" || msg[5].Content != "cancel" {
				t.Errorf("not resumed: %+v", msg)
			}
			fmt.Fprint(w, done)
		default:
			t.Errorf("unexpected prompt: %v", last)
			w.WriteHeader(400)
		}
	})
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("AIW_PLUGIN", filepath.Join(root, "plugin", "aiw.vim"))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "vim", "-Nu", "NONE", "-n", "-i", "NONE", "-es", "-V1", "-S", filepath.Join(root, "test.vim")).CombinedOutput()
	if err != nil {
		t.Fatalf("Vim: %v: %s", err, out)
	}
}
