package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type message struct {
	Role      string  `json:"role"`
	Content   string  `json:"content"`
	Reasoning *string `json:"reasoning_content,omitempty"`
	Calls     []call  `json:"tool_calls,omitempty"`
	ID        string  `json:"tool_call_id,omitempty"`
}

type call struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type usage struct {
	Prompt     *int     `json:"prompt_tokens"`
	Completion *int     `json:"completion_tokens"`
	Total      *int     `json:"total_tokens"`
	Cost       *float64 `json:"cost"`
	Window     *int     `json:"context_window"`
	CacheHit   *int     `json:"prompt_cache_hit_tokens"`
	OpenCode   struct {
		Allowance *float64 `json:"allowance"`
		Tokens    struct {
			CacheRead *int `json:"cache_read"`
		} `json:"tokens"`
	} `json:"opencode"`
	Details struct {
		Cached *int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type meter struct {
	Reported usage
	Context  *int
}

func sum[T int | float64](a, b *T) *T {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	v := *a + *b
	return &v
}

func (m *meter) add(u usage) {
	if u.Total == nil && u.Prompt != nil && u.Completion != nil {
		u.Total = sum(u.Prompt, u.Completion)
	}
	r := &m.Reported
	r.Prompt = sum(r.Prompt, u.Prompt)
	r.Completion = sum(r.Completion, u.Completion)
	r.Total = sum(r.Total, u.Total)
	cached := u.Details.Cached
	if cached == nil {
		cached = u.CacheHit
	}
	if cached == nil {
		cached = u.OpenCode.Tokens.CacheRead
	}
	r.Details.Cached = sum(r.Details.Cached, cached)
	r.OpenCode.Allowance = sum(r.OpenCode.Allowance, u.OpenCode.Allowance)
	r.Cost = sum(r.Cost, u.Cost)
	m.Context, r.Window = u.Prompt, u.Window
}

func count(n *int) string {
	if n == nil {
		return "?"
	}
	return strconv.Itoa(*n)
}

func (m meter) String() string {
	u := m.Reported
	cost := "?"
	if u.Cost != nil {
		cost = strconv.FormatFloat(*u.Cost, 'g', 8, 64)
	}
	if a := u.OpenCode.Allowance; a != nil {
		cost += fmt.Sprintf(", Go allowance used $%.8g", *a)
	}
	return fmt.Sprintf("reported: %s tokens, %s in / %s out, %s cached, cost %s; last context %s/%s",
		count(u.Total), count(u.Prompt), count(u.Completion), count(u.Details.Cached), cost, count(m.Context), count(u.Window))
}

type model struct{ endpoint, name, key, effort, session string }

func config() (model, error) {
	m := model{
		endpoint: os.Getenv("AIW_ENDPOINT"), name: os.Getenv("AIW_MODEL"),
		key: os.Getenv("AIW_API_KEY"), effort: os.Getenv("AIW_REASONING_EFFORT"),
	}
	if m.endpoint == "" {
		m.endpoint = "https://api.openai.com/v1/chat/completions"
	}
	u, err := url.Parse(m.endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return m, errors.New("AIW_ENDPOINT must be an HTTPS URL or loopback HTTP without credentials or query")
	}
	if m.name == "" {
		return m, errors.New("set AIW_MODEL")
	}
	if m.key == "" && u.Scheme == "https" {
		return m, errors.New("set AIW_API_KEY")
	}
	return m, nil
}

var client = http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

const tools = `[{"type":"function","function":{"name":"bash","description":"Run a shell command in the project.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}}}]`

func (m model) ask(ctx context.Context, history []message, meter *meter, emit func(string)) (message, error) {
	payload := map[string]any{
		"model": m.name, "messages": history, "tools": json.RawMessage(tools),
		"stream": true, "stream_options": map[string]bool{"include_usage": true},
	}
	if m.effort != "" {
		payload["reasoning_effort"] = m.effort
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return message{}, err
	}
	for attempt := 0; ; attempt++ {
		reply, u, delay, err := m.request(ctx, body, time.Second<<attempt, emit)
		if err == nil || u != (usage{}) {
			meter.add(u)
		}
		if ctx.Err() != nil {
			return reply, ctx.Err()
		}
		if err != nil && m.key != "" {
			err = errors.New(strings.ReplaceAll(err.Error(), m.key, "[redacted]"))
		}
		if delay == 0 || attempt == 2 {
			return reply, err
		}
		emit(fmt.Sprintf("\n[%s; retrying in %s]\n", err, delay))
		select {
		case <-ctx.Done():
			return message{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

var interrupted = errors.New("interrupted model stream")

type apiError struct {
	Code          any
	Type, Message string
}

func (e apiError) Error() string {
	code := e.Type
	if e.Code != nil {
		code = fmt.Sprint(e.Code)
	}
	return safe(strings.TrimSpace(code + " " + e.Message))
}

func (m model) request(ctx context.Context, body []byte, delay time.Duration, emit func(string)) (message, usage, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", m.endpoint, bytes.NewReader(body))
	if err != nil {
		return message{}, usage{}, 0, errors.New("invalid request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if req.URL.Hostname() == "opencode.ai" && strings.HasPrefix(req.URL.Path, "/inference/go/") {
		req.Header.Set("User-Agent", "Aiw")
		req.Header.Set("X-OpenCode-Session", m.session)
	}
	if m.key != "" {
		req.Header.Set("Authorization", "Bearer "+m.key)
	}
	resp, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		if !errors.As(err, &op) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !os.IsTimeout(err) {
			delay = 0
		}
		return message{}, usage{}, delay, fmt.Errorf("model request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var problem struct{ Error apiError }
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&problem)
		if problem.Error.Code == "context_length_exceeded" {
			return message{}, usage{}, 0, fmt.Errorf("context limit exceeded: %s", problem.Error)
		}
		switch resp.StatusCode {
		case 408, 429, 500, 502, 503, 504:
			after := resp.Header.Get("Retry-After")
			if seconds, err := strconv.ParseUint(after, 10, 31); err == nil {
				delay = max(delay, time.Duration(seconds)*time.Second)
			} else if when, err := http.ParseTime(after); err == nil {
				delay = max(delay, time.Until(when))
			}
		default:
			delay = 0
		}
		return message{}, usage{}, delay, fmt.Errorf("model HTTP %d %s", resp.StatusCode, problem.Error)
	}
	reply, u, err := stream(resp.Body, emit)
	if !errors.Is(err, interrupted) {
		delay = 0
	}
	return reply, u, delay, err
}

type chunk struct {
	Usage   *usage
	Error   *apiError
	Choices []struct {
		Index  int
		Finish string `json:"finish_reason"`
		Delta  struct {
			Content   string
			Reasoning *string `json:"reasoning_content"`
			Calls     []struct {
				Index *int
				call
			} `json:"tool_calls"`
		}
	}
}

func stream(r io.Reader, emit func(string)) (message, usage, error) {
	reply := message{Role: "assistant"}
	var meter usage
	var text, reasoning strings.Builder
	fail := func(err error) (message, usage, error) {
		return message{Content: text.String()}, meter, err
	}
	var finish string
	// Bound malformed streams and never run instructions from a partial reply.
	input := &io.LimitedReader{R: r, N: 8 << 20}
	scan := bufio.NewScanner(input)
	scan.Buffer(nil, 1<<20)
	for scan.Scan() {
		data, ok := strings.CutPrefix(scan.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			reply.Content = text.String()
			if reply.Reasoning != nil {
				*reply.Reasoning = reasoning.String()
			}
			if finish == "tool_calls" && len(reply.Calls) != 0 {
				if _, ok := callIDs(reply.Calls); !ok {
					return fail(errors.New("invalid tool calls"))
				}
				return reply, meter, nil
			}
			if finish == "stop" && len(reply.Calls) == 0 && reply.Content != "" {
				return reply, meter, nil
			}
			return fail(errors.New("incomplete response or output limit"))
		}
		var event chunk
		if json.Unmarshal([]byte(data), &event) != nil {
			return fail(errors.New("invalid model stream"))
		}
		if event.Usage != nil {
			meter = *event.Usage
		}
		if event.Error != nil {
			return fail(fmt.Errorf("model stream error: %s", event.Error))
		}
		if len(event.Choices) == 0 {
			continue
		}
		c := event.Choices[0]
		if finish != "" || len(event.Choices) != 1 || c.Index != 0 {
			return fail(errors.New("unexpected model choice"))
		}
		finish = c.Finish
		if c.Delta.Reasoning != nil {
			reply.Reasoning = c.Delta.Reasoning
			reasoning.WriteString(*c.Delta.Reasoning)
		}
		if c.Delta.Content != "" {
			text.WriteString(c.Delta.Content)
			emit(c.Delta.Content)
		}
		for _, d := range c.Delta.Calls {
			if d.Index == nil || *d.Index < 0 || *d.Index > len(reply.Calls) {
				return fail(errors.New("invalid tool index"))
			}
			if *d.Index == len(reply.Calls) {
				reply.Calls = append(reply.Calls, call{})
			}
			dst := &reply.Calls[*d.Index]
			dst.ID += d.ID
			dst.Type += d.Type
			dst.Function.Name += d.Function.Name
			dst.Function.Arguments += d.Function.Arguments
		}
	}
	if input.N == 0 || errors.Is(scan.Err(), bufio.ErrTooLong) {
		return fail(errors.New("model stream too large"))
	}
	if text.Len() > 0 {
		return fail(errors.New("interrupted model stream after partial output"))
	}
	return fail(interrupted)
}
