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
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	buildC = `set -e
test -z "$AIW_API_KEY"
printf '%s\n' '#include <stdio.h>' 'int main(void) { printf("%d\n", 6 * 7); }' > answer.c
gcc -std=c11 -Wall -Werror answer.c -o answer
./answer`
	rewrite  = `grep -q create "$AIW_HISTORY" && grep -q resume "$AIW_CONTEXT" && echo '[{"role":"assistant","content":"summary"},{"role":"user","content":"next"}]' > "$AIW_CONTEXT" && echo saved`
	badEdit  = `echo '[{"role":"tool","tool_call_id":"orphan","content":"bad"}]' > "$AIW_CONTEXT" && exit 7`
	checkLog = `grep -q complete "$AIW_HISTORY"`
	pause    = `(sleep 2; touch escaped) & echo "$$" >> signal; wait`
	vimTool  = `echo vim-tool`
)

func fixture(t *testing.T, respond func(http.ResponseWriter, *http.Request, []message)) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var q struct {
			Model    string
			Effort   *string `json:"reasoning_effort"`
			Stream   bool
			Tools    []call
			Messages []message
		}
		if err != nil || json.Unmarshal(raw, &q) != nil || !q.Stream || r.Method != "POST" ||
			len(q.Tools) != 1 || q.Tools[0].Function.Name != "bash" || len(q.Messages) < 2 ||
			r.Header.Get("Authorization") != "Bearer private-fixture" || bytes.Contains(raw, []byte("private-fixture")) {
			t.Error("bad model request")
			w.WriteHeader(400)
			return
		}
		if q.Messages[len(q.Messages)-1].Content == "selected" {
			if q.Model != "other-model" || q.Effort == nil || *q.Effort != "high" {
				t.Error("missing model or reasoning override")
			}
		} else if q.Model != "test" || bytes.Contains(raw, []byte(`"reasoning_effort"`)) {
			t.Error("unexpected model or reasoning override")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		respond(w, r, q.Messages)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AIW_MODEL", "test")
	t.Setenv("AIW_REASONING_EFFORT", "")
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
			bashReply(w, buildC)
		case "resume":
			if len(msg) != 6 || msg[1].Content != "create" {
				t.Error("history missing")
			}
			bashReply(w, rewrite)
		case "exit 0\nsaved\n":
			if len(msg) != 5 || msg[1].Content != "summary" || msg[2].Content != "next" ||
				!strings.Contains(msg[0].Content, "24 tokens") {
				t.Errorf("wrong context: %+v", msg)
			}
			bashReply(w, badEdit)
		case "exit 7\n\n[invalid context edit; previous context kept]":
			if len(msg) != 7 || msg[1].Content != "summary" || msg[2].Content != "next" ||
				!strings.Contains(msg[0].Content, "36 tokens") {
				t.Errorf("lost prior edit or meter: %+v", msg)
			}
			fallthrough
		case "exit 0\n42\n":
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
		if err != nil || !strings.Contains(output.String(), "complete\n[reported: ") {
			t.Fatalf("%v: %s", err, &output)
		}
	}
	for _, file := range []string{"answer.c", "answer"} {
		if info, err := os.Stat(file); err != nil || info.Size() == 0 {
			t.Fatalf("missing C build output %s: %v", file, err)
		}
	}
	s, err := openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.memory) != 7 || s.memory[0].Content != "summary" || len(s.Turns) != 2 || s.Turns[0].User != "create" ||
		s.Turns[1].User != "resume" || *s.Meter.Reported.Total != 36 || *s.Meter.Reported.Cost != 0.006 {
		t.Fatal("lost history, edits or cumulative usage")
	}
	if _, err := openSession("trial"); err == nil {
		t.Fatal("concurrent writer")
	}
	path := filepath.Join(s.dir.Name(), "session.json")
	// A rewritten message can exceed the old selection limit, including after escaping.
	long := strings.Repeat("<b></b>", 50000)
	s.memory = []message{{Role: "user", Content: long}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s.dir.Close()
	s, err = openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	output, edited, err := s.bash(t.Context(), checkLog, s.memory)
	if err != nil || output != "exit 0\n" || edited[0].Content != long {
		t.Fatalf("bad history or context: %v %s", err, output)
	}
	for _, command := range []string{
		`rm -- "$AIW_CONTEXT"`,
		`rm -- "$AIW_CONTEXT"; mkdir -- "$AIW_CONTEXT"`,
		`rm -- "$AIW_CONTEXT"; mkfifo -- "$AIW_CONTEXT"`,
		`rm -- "$AIW_CONTEXT"; ln -s -- "$AIW_HISTORY" "$AIW_CONTEXT"`,
		`echo null > "$AIW_CONTEXT"`,
		`echo '[{}]' > "$AIW_CONTEXT"`,
		`echo '[] []' > "$AIW_CONTEXT"`,
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		output, edited, err := s.bash(ctx, command, s.memory)
		cancel()
		if err != nil || !strings.Contains(output, "[invalid context edit; previous context kept]") || edited[0].Content != long {
			t.Fatalf("invalid context %q: %v %q", command, err, output)
		}
	}
	output, edited, err = s.bash(t.Context(), `echo '[]' > "$AIW_CONTEXT"; printf out; printf err >&2; exit 7`, s.memory)
	if err != nil || output != "exit 7\nouterr" || len(edited) != 0 {
		t.Fatalf("combined output or empty context: %v %q", err, output)
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("private-fixture")) {
		t.Fatal("session read or host data leak")
	}
	s.dir.Close()
	for _, bad := range [][]byte{raw[:len(raw)/2], bytes.Replace(raw, []byte(`"role":"tool"`), []byte(`"role":null`), 1)} {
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
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if _, err := openSession("trial"); err == nil {
		t.Fatal("accepted session in another project")
	}
}

func TestHistoryWithoutContext(t *testing.T) {
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		if len(msg) != 2 || msg[1].Content != "continue" {
			t.Error("sent archived turns")
		}
		fmt.Fprint(w, done)
	})
	base, work, err := locations()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "old")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(path, "session.json")
	raw := fmt.Sprintf(`{"Work":%q,"Turns":[{"user":"archived","replies":null}],"View":{"from":0,"notes":""}}`, work)
	if err := os.WriteFile(log, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = execute(t.Context(), "old", "continue", func(string) {}, func(s string) { out.WriteString(s) })
	if err != nil || !strings.Contains(out.String(), "history retained") {
		t.Fatalf("start without memory: %v %s", err, &out)
	}
	s, err := history(path, work)
	if err != nil || len(s.Turns) != 2 || s.Turns[0].User != "archived" {
		t.Fatal("lost history")
	}
	if err := os.WriteFile(filepath.Join(path, "context.json"), []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openSession("old"); err == nil {
		t.Fatal("accepted broken context")
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if _, err := openSession("old"); err == nil {
		t.Fatal("accepted orphaned context")
	}
}

func TestLongLoop(t *testing.T) {
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		if len(msg) < 2+2*33 {
			bashReply(w, "echo loop")
		} else {
			fmt.Fprint(w, done)
		}
	})
	var output strings.Builder
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := execute(ctx, "long", "loop", func(string) {}, func(s string) { output.WriteString(s) })
	if err != nil || strings.Count(output.String(), "$ echo loop\n") != 33 {
		t.Fatalf("long loop: %v", err)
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
		bashReply(w, pause)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	run := func(ctx context.Context, p string) error {
		return execute(ctx, "test", p, func(string) {}, func(string) {})
	}
	go func() { result <- run(ctx, "start") }()
	for {
		if info, err := os.Stat("signal"); err == nil && info.Size() > 0 {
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
	before, err := os.ReadFile("signal")
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(before)))
	if err != nil || pid <= 1 || syscall.Kill(pid, 0) != syscall.ESRCH {
		t.Fatalf("Bash job did not stop: %q", before)
	}
	if err := run(t.Context(), "again"); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile("signal"); err != nil || !bytes.Equal(before, after) {
		t.Fatal("replayed interrupted command")
	}
	time.Sleep(2100 * time.Millisecond)
	if _, err := os.Stat("escaped"); !os.IsNotExist(err) {
		t.Fatalf("child survived cancellation: %v", err)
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
	if !output.truncated || output.buf.Len() != 64<<10 {
		t.Fatal("unbounded command output")
	}
}

func TestRetry(t *testing.T) {
	var calls atomic.Int32
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		switch calls.Add(1) {
		case 1:
			bashReply(w, "echo once >> log; exit 9")
		case 2:
			if msg[len(msg)-1].Content != "exit 9\n" {
				t.Error("missing failed command output")
			}
			w.WriteHeader(429)
		case 3:
			var b strings.Builder
			bashReply(&b, "echo partial >> log")
			fmt.Fprint(w, strings.Split(b.String(), "data: [DONE]")[0])
		case 4:
			if len(msg) != 4 || msg[3].Content != "exit 9\n" {
				t.Error("retried different messages")
			}
			fmt.Fprint(w, done)
		default:
			t.Error("extra retry")
			w.WriteHeader(400)
		}
	})
	var output strings.Builder
	err := execute(t.Context(), "retry", "run", func(string) {}, func(s string) { output.WriteString(s) })
	raw, readErr := os.ReadFile("log")
	if err != nil || readErr != nil || string(raw) != "once\n" || strings.Count(output.String(), "retrying") != 2 ||
		!strings.Contains(output.String(), "complete\n[reported: 24 tokens") {
		t.Fatalf("retry: %v %v %q %s", err, readErr, raw, &output)
	}
}

func TestRetryStops(t *testing.T) {
	var calls atomic.Int32
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message) {
		calls.Add(1)
		switch msg[1].Content {
		case "partial":
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`)
		case "auth":
			w.WriteHeader(401)
		case "cancel":
			w.Header().Set("Retry-After", "6")
			w.WriteHeader(429)
		default:
			w.WriteHeader(503)
		}
	})
	for _, prompt := range []string{"auth", "partial", "cancel", "limit"} {
		calls.Store(0)
		ctx, cancel := context.WithCancel(t.Context())
		err := execute(ctx, prompt, prompt, func(string) {}, func(s string) {
			if prompt == "cancel" && strings.Contains(s, "retrying") {
				if !strings.Contains(s, "in 6s") {
					t.Error("ignored Retry-After")
				}
				cancel()
			}
		})
		cancel()
		want := int32(1)
		if prompt == "limit" {
			want = 3
		}
		if err == nil || calls.Load() != want || (prompt == "cancel") != errors.Is(err, context.Canceled) {
			t.Errorf("%s: %d requests, %v", prompt, calls.Load(), err)
		}
	}
}

func TestMeter(t *testing.T) {
	var m meter
	if !strings.Contains(m.String(), "? cached, cost ?; last context ?/?") {
		t.Fatal(m)
	}
	for _, raw := range []string{
		`{"prompt_tokens":20,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":8},"cost":0.1}`,
		`{"prompt_tokens":32,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":12},"cost":0.2,"context_window":1000}`,
	} {
		var u usage
		if err := json.Unmarshal([]byte(raw), &u); err != nil {
			t.Fatal(err)
		}
		m.add(u)
	}
	if m.String() != "reported: 64 tokens, 52 in / 12 out, 20 cached, cost 0.3; last context 32/1000" {
		t.Fatal(m)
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
			bashReply(w, vimTool)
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
