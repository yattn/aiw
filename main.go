package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unicode"
)

func execute(ctx context.Context, name, prompt string, started, emit func(string)) error {
	m, err := config()
	if err != nil {
		return err
	}
	s, err := openSession(name)
	if err != nil {
		return err
	}
	defer s.dir.Close()
	started(filepath.Base(s.dir.Name()))
	return s.run(ctx, m, prompt, emit)
}

func receive(in *json.Decoder) (int, string, bool, error) {
	var id int
	var request struct {
		Prompt string
		Cancel bool
	}
	pair := []any{&id, &request}
	if err := in.Decode(&pair); err != nil || len(pair) != 2 || id <= 0 {
		return 0, "", false, errors.New("invalid Vim request")
	}
	return id, request.Prompt, request.Cancel, nil
}

// One Vim job per prompt. Keep reading so cancellation also works during I/O.
func vim(name string) error {
	in := json.NewDecoder(os.Stdin)
	id, prompt, stop, err := receive(in)
	if err != nil || stop {
		return errors.New("expected a prompt")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	out := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	send := func(n int, key, value string) {
		mu.Lock()
		defer mu.Unlock()
		if out.Encode([]any{n, map[string]string{key: value}}) != nil {
			cancel()
		}
	}
	go func() {
		n, _, stop, err := receive(in)
		if err == nil && stop {
			send(n, "status", "cancelling")
		}
		cancel()
	}()
	err = execute(ctx, name, prompt, func(id string) { send(0, "session", id) }, func(t string) { send(0, "text", t) })
	if errors.Is(err, context.Canceled) {
		send(id, "status", "cancelled")
	} else if err != nil {
		send(id, "error", err.Error())
	} else {
		send(id, "status", "done")
	}
	return nil
}

func safe(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\t' && r != '\n' {
			return -1
		}
		return r
	}, s)
}

func run() error {
	name := flag.String("session", "", "start or resume this session")
	channel := flag.Bool("vim", false, "read from a Vim JSON channel")
	flag.Parse()
	if *channel {
		return vim(*name)
	}
	prompt := strings.Join(flag.Args(), " ")
	if flag.NArg() == 0 {
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return errors.New("usage: aiw [-session ID] prompt")
		}
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		prompt = string(raw)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return execute(ctx, *name, prompt,
		func(id string) { fmt.Fprintln(os.Stderr, "session:", id) },
		func(s string) { fmt.Print(safe(s)) })
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "aiw:", safe(err.Error()))
		os.Exit(1)
	}
}
