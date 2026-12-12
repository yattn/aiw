package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	Calls   []call `json:"tool_calls,omitempty"`
	ID      string `json:"tool_call_id,omitempty"`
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
}

func (u usage) String() string {
	var s []string
	if u.Total != nil {
		s = append(s, fmt.Sprintf("%d tokens", *u.Total))
	} else if u.Prompt != nil && u.Completion != nil {
		s = append(s, fmt.Sprintf("%d in / %d out", *u.Prompt, *u.Completion))
	}
	if u.Cost != nil {
		s = append(s, fmt.Sprintf("cost %g", *u.Cost))
	}
	if len(s) == 0 {
		return "usage unknown"
	}
	return strings.Join(s, ", ")
}

type model struct{ endpoint, name, key string }

func config() (model, error) {
	m := model{os.Getenv("AIW_ENDPOINT"), os.Getenv("AIW_MODEL"), os.Getenv("AIW_API_KEY")}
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
	Timeout:       5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

const tools = `[{"type":"function","function":{"name":"bash","description":"Run a shell command in the project.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}}}]`

func (m model) ask(ctx context.Context, history []message, emit func(string)) (message, usage, error) {
	body, err := json.Marshal(map[string]any{
		"model": m.name, "messages": history, "tools": json.RawMessage(tools),
		"stream": true, "stream_options": map[string]bool{"include_usage": true},
	})
	if err != nil {
		return message{}, usage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", m.endpoint, bytes.NewReader(body))
	if err != nil {
		return message{}, usage{}, errors.New("invalid request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if m.key != "" {
		req.Header.Set("Authorization", "Bearer "+m.key)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return message{}, usage{}, ctx.Err()
		}
		return message{}, usage{}, errors.New("model request failed (check URL, network and timeout)")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var problem struct{ Error struct{ Code string } }
		json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&problem)
		if problem.Error.Code == "context_length_exceeded" {
			return message{}, usage{}, errors.New("context limit exceeded; start a new session")
		}
		return message{}, usage{}, fmt.Errorf("model HTTP %d", resp.StatusCode)
	}
	return stream(resp.Body, emit)
}

type chunk struct {
	Usage   *usage
	Error   json.RawMessage
	Choices []struct {
		Index  int
		Finish string `json:"finish_reason"`
		Delta  struct {
			Content string
			Calls   []struct {
				Index *int
				call
			} `json:"tool_calls"`
		}
	}
}

func stream(r io.Reader, emit func(string)) (message, usage, error) {
	reply := message{Role: "assistant"}
	var meter usage
	var text strings.Builder
	var finish string
	// Bound malformed streams and never run instructions from a partial reply.
	scan := bufio.NewScanner(io.LimitReader(r, 8<<20))
	scan.Buffer(nil, 1<<20)
	for scan.Scan() {
		data, ok := strings.CutPrefix(scan.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			reply.Content = text.String()
			if finish == "tool_calls" && len(reply.Calls) != 0 || finish == "stop" && len(reply.Calls) == 0 && reply.Content != "" {
				return reply, meter, nil
			}
			return message{}, meter, errors.New("incomplete response or output limit")
		}
		var event chunk
		if json.Unmarshal([]byte(data), &event) != nil || len(event.Error) > 0 {
			return message{}, meter, errors.New("invalid model stream")
		}
		if event.Usage != nil {
			meter = *event.Usage
		}
		if len(event.Choices) == 0 {
			continue
		}
		c := event.Choices[0]
		if finish != "" || len(event.Choices) != 1 || c.Index != 0 {
			return message{}, meter, errors.New("unexpected model choice")
		}
		finish = c.Finish
		if c.Delta.Content != "" {
			text.WriteString(c.Delta.Content)
			emit(c.Delta.Content)
		}
		for _, d := range c.Delta.Calls {
			if d.Index == nil || *d.Index < 0 || *d.Index > len(reply.Calls) || *d.Index >= 32 {
				return message{}, meter, errors.New("invalid tool index")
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
	return message{}, meter, errors.New("interrupted model stream")
}
