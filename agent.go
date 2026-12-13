package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const instructions = "Bash starts in the project directory with the user's permissions. " +
	"$AIW_HISTORY contains the full log (Turns). $AIW_CONTEXT is an editable JSON array of Chat Completions messages. " +
	"The current assistant call and its tool results are appended after your edits."

func (s *session) run(ctx context.Context, m model, prompt string, emit func(string)) error {
	if strings.TrimSpace(prompt) == "" {
		return errors.New("empty prompt")
	}
	start := time.Now()
	status := func() string {
		return fmt.Sprintf("%s; elapsed %s", s.Meter, time.Since(start).Round(time.Millisecond))
	}
	s.Turns = append(s.Turns, turn{User: prompt})
	t := &s.Turns[len(s.Turns)-1]
	s.Context = append(s.Context, message{Role: "user", Content: prompt})
	if err := s.save(); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Keep the prefix stable and the final user or tool role intact.
		messages := append([]message{{Role: "system", Content: instructions}}, s.Context...)
		messages[len(messages)-1].Content += "\n\n[Aiw " + status() + "]"
		before := s.Meter
		reply, err := m.ask(ctx, messages, &s.Meter, emit)
		if err == nil || s.Meter != before {
			emit("\n[" + status() + "]\n")
		}
		if err != nil {
			t.Partial = reply.Content
			if t.Partial != "" || s.Meter != before {
				return errors.Join(err, s.save())
			}
			return err
		}

		// Checkpoint complete tool pairs before side effects. Never replay on resume.
		first := len(t.Replies)
		t.Replies = append(t.Replies, reply)
		t.Replies[first].Reasoning = nil
		for _, c := range reply.Calls {
			t.Replies = append(t.Replies, message{Role: "tool", ID: c.ID, Content: "interrupted; inspect files before retrying"})
		}
		results := t.Replies[first+1:]
		prefix := s.Context
		checkpoint := func() error {
			s.Context = append(append(prefix, reply), results...)
			return s.save()
		}
		if err := checkpoint(); err != nil || len(results) == 0 {
			return err
		}
		for i, c := range reply.Calls {
			if err := ctx.Err(); err != nil {
				return err
			}
			cmd, err := command(c)
			if err != nil {
				results[i].Content = err.Error()
			} else {
				emit("$ " + cmd + "\n")
				results[i].Content, prefix, err = s.bash(ctx, cmd, prefix)
				if err != nil {
					return err
				}
			}
			if err := checkpoint(); err != nil {
				return err
			}
			emit(results[i].Content + "\n")
		}
	}
}
