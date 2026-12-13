package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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

func fixture(t *testing.T, respond func(http.ResponseWriter, *http.Request, []message, string)) {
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
		last := &q.Messages[len(q.Messages)-1]
		content, status, ok := strings.Cut(last.Content, "\n\n[Aiw ")
		if !ok || !strings.HasPrefix(status, "reported: ") || q.Messages[0].Content != instructions ||
			(last.Role != "user" && last.Role != "tool") {
			t.Error("misplaced resource meter")
		}
		last.Content = content
		for _, prev := range q.Messages[:len(q.Messages)-1] {
			if strings.Contains(prev.Content, "\n\n[Aiw reported: ") {
				t.Error("stale meter in cached prefix")
			}
		}
		if r.Header.Get("X-OpenCode-Session") != "" {
			t.Error("sent OpenCode header to another host")
		}
		if last.Content == "selected" {
			if q.Model != "other-model" || q.Effort == nil || *q.Effort != "high" {
				t.Error("missing model or reasoning override")
			}
		} else if q.Model != "test" || bytes.Contains(raw, []byte(`"reasoning_effort"`)) {
			t.Error("unexpected model or reasoning override")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		respond(w, r, q.Messages, status)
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
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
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
				!strings.Contains(status, "24 tokens") {
				t.Errorf("wrong context: %+v", msg)
			}
			bashReply(w, badEdit)
		case "exit 7\n\n[invalid context edit; previous context kept]":
			if len(msg) != 7 || msg[1].Content != "summary" || msg[2].Content != "next" ||
				!strings.Contains(status, "36 tokens") {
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
	if len(s.Context) != 7 || s.Context[0].Content != "summary" || len(s.Turns) != 2 || s.Turns[0].User != "create" ||
		s.Turns[1].User != "resume" || *s.Meter.Reported.Total != 36 || *s.Meter.Reported.Cost != 0.006 {
		t.Fatal("lost history, edits or cumulative usage")
	}
	if _, err := openSession("trial"); err == nil {
		t.Fatal("concurrent writer")
	}
	path := filepath.Join(s.dir.Name(), "session.json")
	// A rewritten message can exceed the old selection limit, including after escaping.
	long := strings.Repeat("<b></b>", 50000)
	s.Context = []message{{Role: "user", Content: long}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s.dir.Close()
	s, err = openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	output, edited, err := s.bash(t.Context(), checkLog, s.Context)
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
		output, edited, err := s.bash(ctx, command, s.Context)
		cancel()
		if err != nil || !strings.Contains(output, "[invalid context edit; previous context kept]") || edited[0].Content != long {
			t.Fatalf("invalid context %q: %v %q", command, err, output)
		}
	}
	output, edited, err = s.bash(t.Context(), `echo '[]' > "$AIW_CONTEXT"; printf out; printf err >&2; exit 7`, s.Context)
	if err != nil || output != "exit 7\nouterr" || len(edited) != 0 {
		t.Fatalf("combined output or empty context: %v %q", err, output)
	}
	raw, err := os.ReadFile(path)
	if err != nil || bytes.Contains(raw, []byte("private-fixture")) {
		t.Fatal("session read or host data leak")
	}
	s.dir.Close()
	for _, bad := range [][]byte{raw[:len(raw)/2], bytes.Replace(raw, []byte(`"role":"user"`), []byte(`"role":"tool"`), 1)} {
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

func TestCheckpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	s.Turns = []turn{{User: "first"}}
	s.Context = []message{{Role: "user", Content: "edited"}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	s.Turns[0].User = "changed"
	s.Context[0].Content = "lost"
	s.Meter.Reported.Cost = new(math.NaN())
	if err := s.save(); err == nil {
		t.Fatal("saved invalid meter")
	}
	path := s.dir.Name()
	s.dir.Close()
	files, err := os.ReadDir(path)
	if err != nil || len(files) != 1 || files[0].Name() != "session.json" {
		t.Fatalf("expected one checkpoint: %v, %v", files, err)
	}
	s, err = openSession("trial")
	if err != nil {
		t.Fatal(err)
	}
	s.dir.Close()
	if s.Turns[0].User != "first" || s.Context[0].Content != "edited" || s.Meter.Reported.Cost != nil {
		t.Fatal("inconsistent checkpoint")
	}
	log := filepath.Join(path, "session.json")
	old := []byte(fmt.Sprintf(`{"Work":%q,"Turns":[{"user":"first"}]}`, s.Work))
	if err := os.WriteFile(log, old, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openSession("trial"); err == nil {
		t.Fatal("accepted session without context")
	}
	if raw, err := os.ReadFile(log); err != nil || !bytes.Equal(raw, old) {
		t.Fatal("changed incompatible session")
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOpenCode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AIW_ENDPOINT", "https://opencode.ai/inference/go/openai/v1/chat/completions")
	t.Setenv("AIW_API_KEY", "fixture")
	t.Setenv("AIW_MODEL", "test")
	defer func() { client.Transport = nil }()
	client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.UserAgent() != "Aiw" || r.Header.Get("X-OpenCode-Session") != "sample" {
			t.Fatal("missing client or session ID")
		}
		var q struct{ Messages []message }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		msg := q.Messages
		var body bytes.Buffer
		switch len(msg) {
		case 2:
			fmt.Fprintln(&body, `data: {"choices":[{"delta":{"reasoning_content":"part-"}}]}`)
			fmt.Fprintln(&body, `data: {"choices":[{"delta":{"reasoning_content":"one"}}]}`)
			bashReply(&body, "echo ok")
		case 4, 6:
			if msg[2].Reasoning == nil || *msg[2].Reasoning != "part-one" || msg[3].ID != "a" {
				t.Fatal("missing provider field after tool call")
			}
			if len(msg) == 6 && (msg[4].Reasoning == nil || *msg[4].Reasoning != "part-two") {
				t.Fatal("missing provider field on resume")
			}
			fmt.Fprintln(&body, `data: {"choices":[{"delta":{"reasoning_content":"part-two","content":"ok"},"finish_reason":"stop"}]}`)
			fmt.Fprintln(&body, `data: {"choices":[],"usage":{"cost":0,"opencode":{"allowance":0.002,"tokens":{"cache_read":8}}}}`)
			fmt.Fprintln(&body, "data: [DONE]")
		default:
			t.Fatalf("unexpected message count %d", len(msg))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(&body)}, nil
	})
	var output strings.Builder
	for _, prompt := range []string{"start", "continue"} {
		if err := execute(t.Context(), "sample", prompt, func(string) {}, func(s string) { output.WriteString(s) }); err != nil {
			t.Fatal(err)
		}
	}
	s, err := openSession("sample")
	if err != nil {
		t.Fatal(err)
	}
	defer s.dir.Close()
	log, _ := json.Marshal(s.Turns)
	if strings.Contains(output.String(), "part-") || bytes.Contains(log, []byte("reasoning_content")) ||
		!strings.Contains(output.String(), "Go allowance used $0.004") || !strings.Contains(output.String(), "16 cached") {
		t.Fatal("bad transcript or usage totals")
	}
}

func TestLongLoop(t *testing.T) {
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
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
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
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
	if _, err := command(bad.Calls[0]); err == nil {
		t.Fatal("accepted unknown command")
	}
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"code":"context_length_exceeded","message":"too long private-fixture"}}`)
	})
	err = execute(t.Context(), "", "request", func(string) {}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "context_length_exceeded too long [redacted]") || strings.Contains(err.Error(), "private-fixture") {
		t.Fatal(err)
	}
	t.Setenv("AIW_ENDPOINT", "http://example.com")
	if _, err := config(); err == nil {
		t.Fatal("accepted insecure endpoint")
	}
	s, err := openSession("output")
	if err != nil {
		t.Fatal(err)
	}
	defer s.dir.Close()
	out, _, err := s.bash(t.Context(), `printf '%100000sEND' ''`, []message{})
	if err != nil || !strings.HasSuffix(out, "END") || len(out) != 100010 {
		t.Fatalf("truncated output: %d bytes, %v", len(out), err)
	}
}

func TestToolPairs(t *testing.T) {
	var calls []call
	if err := json.Unmarshal([]byte(`[
		{"id":"a","type":"function","function":{"name":"bash","arguments":"redacted"}},
		{"id":"b","type":"function","function":{"name":"bash","arguments":"{}"}}
	]`), &calls); err != nil {
		t.Fatal(err)
	}
	messages := []message{{Role: "assistant", Calls: calls}, {Role: "tool", ID: "b"}, {Role: "tool", ID: "a"}}
	if !validMessages(messages) || validMessages(messages[:2]) {
		t.Fatal("wrong handling of reordered or missing tool results")
	}
	messages[2].ID = "b"
	if validMessages(messages) {
		t.Fatal("duplicate tool result")
	}
	calls[0].ID = "b"
	if _, ok := callIDs(calls); ok {
		t.Fatal("duplicate tool ID")
	}
}

func TestRetry(t *testing.T) {
	var calls atomic.Int32
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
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
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
		calls.Add(1)
		switch msg[1].Content {
		case "partial":
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`)
		case "stream-error":
			fmt.Fprintln(w, `data: {"error":{"code":400,"message":"bad request private-fixture"}}`)
		case "auth":
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":{"type":"authentication_error","message":"bad request private-fixture"}}`)
		case "cancel":
			w.Header().Set("Retry-After", "6")
			w.WriteHeader(429)
		default:
			w.WriteHeader(503)
		}
	})
	for _, prompt := range []string{"auth", "stream-error", "partial", "cancel", "limit"} {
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
		if (prompt == "stream-error" || prompt == "auth") && (err == nil || !strings.Contains(err.Error(), "bad request [redacted]")) {
			t.Errorf("missing or unredacted diagnostic: %v", err)
		}
		if prompt == "partial" {
			s, err := openSession(prompt)
			if err != nil {
				t.Fatal(err)
			}
			s.dir.Close()
			if s.Turns[0].Partial != "partial" || len(s.Context) != 1 {
				t.Fatal("partial text must stay in history only")
			}
		}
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
		`{"prompt_tokens":20,"completion_tokens":4,"prompt_cache_hit_tokens":8,"cost":0.1}`,
		`{"prompt_tokens":32,"completion_tokens":8,"prompt_tokens_details":{"cached_tokens":12},"prompt_cache_hit_tokens":12,"cost":0.2,"context_window":1000}`,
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
	fixture(t, func(w http.ResponseWriter, r *http.Request, msg []message, status string) {
		last := msg[len(msg)-1]
		switch last.Content {
		case "first\nsecond":
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"bad","type":"function","function":{"name":"bash","arguments":"{\"command\":\"touch invalid\"} junk"}}]},"finish_reason":"tool_calls"}]}`)
			fmt.Fprintln(w, "data: [DONE]")
		case "invalid bash arguments: expected a nonempty command string":
			if _, err := os.Stat("invalid"); !os.IsNotExist(err) {
				t.Error("ran a command with malformed arguments")
			}
			if last.Role != "tool" || last.ID != "bad" {
				t.Error("tool error did not match the bad call")
			}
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
			if len(msg) != 9 || msg[1].Content != "first\nsecond" || msg[7].Content != "cancel" {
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
