package main

// remedy deadletter list: the incidents parked as dead letters (switch dead_letter.max_failures): incident, alert,
// step:cause, failures, when, the last error. Read only; a retry (removing the mark) is a later step.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/MIERAI/remedy-platform/internal/deadletter"
	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/store"
)

func init() {
	register("deadletter", "停放的事件(死信): list — 事件、告警、步骤:原因、失败次数、停放时间、最后的错误(只读)", func(args []string) error {
		return runDeadLetter(context.Background(), os.Stdout, args)
	})
}

const deadLetterUsage = "usage: remedy deadletter list [-config remedy.yaml | -db <state>/remedy.db]"

func runDeadLetter(ctx context.Context, out io.Writer, args []string) error {
	if len(args) < 1 || args[0] != "list" {
		return errors.New(deadLetterUsage)
	}
	fs := flag.NewFlagSet("deadletter list", flag.ContinueOnError)
	cfg := fs.String("config", "remedy.yaml", "config (its state directory holds the store)")
	db := fs.String("db", "", "the store (overrides -config)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(deadLetterUsage)
	}
	path := *db
	if path == "" {
		c, err := server.LoadConfig(*cfg)
		if err != nil {
			return err
		}
		path = filepath.Join(c.Path(c.State), "remedy.db")
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	st, err := store.Open(ctx, path)
	if err != nil {
		return err
	}
	defer st.Close()
	all, err := st.ListByState(ctx) // every state: a parked incident is report-only, later resolved when its alert cleared
	if err != nil {
		return err
	}
	return writeDeadLetters(out, deadletter.List(all))
}

func writeDeadLetters(out io.Writer, es []deadletter.Entry) error {
	if len(es) == 0 {
		_, err := fmt.Fprintln(out, "(没有停放的事件)")
		return err
	}
	for _, e := range es {
		f := e.Failures
		if _, err := fmt.Fprintf(out, "%s  %-13s %-24s %-20s %d 次  %s → %s  %s\n", e.Incident, e.State, e.Alert, e.Parked, f.Count,
			f.First.UTC().Format(time.RFC3339), e.At.UTC().Format(time.RFC3339), f.Error); err != nil {
			return err
		}
	}
	return nil
}
