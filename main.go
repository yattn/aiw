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
	m.session = filepath.Base(s.dir.Name())
	started(m.session)
	return s.run(ctx, m, prompt, emit)
}

// One Vim job per prompt. Closing the input cancels work without closing output.
func vim(name string) error {
	var id int
	var prompt string
	pair := []any{&id, &prompt}
	if err := json.NewDecoder(os.Stdin).Decode(&pair); err != nil || len(pair) != 2 || id <= 0 {
		return errors.New("invalid Vim request")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		io.Copy(io.Discard, os.Stdin)
		cancel()
	}()
	out := json.NewEncoder(os.Stdout)
	send := func(n int, key, value string) {
		if out.Encode([]any{n, map[string]string{key: value}}) != nil {
			cancel()
		}
	}
	err := execute(ctx, name, prompt, func(id string) { send(0, "session", id) }, func(t string) { send(0, "text", t) })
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
	list := flag.Bool("sessions", false, "list sessions in this project as JSON")
	log := flag.String("history", "", "show the session transcript as JSON")
	channel := flag.Bool("vim", false, "read from a Vim JSON channel")
	flag.Parse()
	if *list || *log != "" {
		return sessions(*log)
	}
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
