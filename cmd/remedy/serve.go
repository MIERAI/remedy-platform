package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/intake"
	"github.com/MIERAI/remedy-platform/internal/server"
	"github.com/MIERAI/remedy-platform/internal/supervise"
)

// wiring: constructors for the store, forge, proposer and ledger.
var wiring = server.DefaultWiring()

func init() {
	register("serve", "常驻运行闭环(--config remedy.yaml): 收症状 → 诊断 → PR → 效果确认", runServe)
	register("once", "跑一遍闭环就退出(--config remedy.yaml [--symptom FILE]; 给 CronJob 用)", runOnce)
	register("live", "标记事件的修复已经上线: remedy live <事件> [--at RFC3339] --config remedy.yaml", runLive)
}

func build(path string) (*server.Built, *slog.Logger, error) {
	if path == "" {
		return nil, nil, errors.New("--config is required")
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	c, err := server.LoadConfig(path)
	if err != nil {
		return nil, nil, err
	}
	b, err := server.Build(c, wiring, log)
	if err != nil {
		return nil, nil, err
	}
	return b, log, nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfg := fs.String("config", "remedy.yaml", "配置文件")
	listen := fs.String("listen", "", "HTTP 地址(覆盖配置的 listen): POST /alertmanager, GET /healthz")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := server.LoadConfig(*cfg)
	if err != nil {
		return err
	}
	b, log, err := build(*cfg)
	if err != nil {
		return err
	}
	defer b.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	addr := c.Listen
	if *listen != "" {
		addr = *listen
	}
	if addr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
		mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
			_ = supervise.WriteMetrics(w)                // supervision faults
			_ = server.WriteRestartMetrics(w)            // escalations (restart limits)
			_ = intake.WriteInternalAnnotationMetrics(w) // alert annotations with the platform's prefix, dropped
			_ = b.DeadLetters.WriteMetrics(w)            // intake dead letters, unmapped alerts (dead_letter; nil = nothing)
			_ = b.Parked.WriteMetrics(w)                 // parked incidents (dead_letter.max_failures; nil = nothing)
			_ = b.Storm.WriteMetrics(w)                  // alert storm, waiting, inbox merges (intake.storm; nil = nothing)
		})
		if b.Webhook != nil {
			mux.Handle("/alertmanager", b.Webhook)
		}
		srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("http", "err", err)
				stop()
			}
		}()
		defer func() {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
		}()
		log.Info("listening", "addr", addr)
	}
	if b.DeadLetters != nil || b.Storm != nil { // the unmapped alert names and the storm's lines, once per pass interval (the loop's report is the kernel's)
		go func() {
			iv := time.Duration(c.Interval)
			if iv <= 0 {
				iv = time.Minute
			}
			t := time.NewTicker(iv)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					b.LogIntakeRound(log)
				}
			}
		}()
	}
	err = b.Server.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func runOnce(args []string) error {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	cfg := fs.String("config", "remedy.yaml", "配置文件")
	symptom := fs.String("symptom", "", "另外手工送入的症状(symptom/v1 JSON, 单个或数组; 例: 从过去的告警整理出来的)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var manual []contract.Symptom
	if *symptom != "" {
		var err error
		if manual, err = loadSymptoms(*symptom); err != nil {
			return err
		}
	}
	b, log, err := build(*cfg)
	if err != nil {
		return err
	}
	defer b.Close()
	if len(manual) > 0 {
		if err := b.Server.Accept(context.Background(), manual); err != nil {
			return err
		}
	}
	r, err := b.Server.Once(context.Background())
	b.LogIntakeRound(log) // dead_letter: the pass's unmapped alert names (nothing when off)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(r)
	if err != nil {
		return err
	}
	if len(r.Errors) > 0 {
		return fmt.Errorf("%d 个错误(见 errors)", len(r.Errors))
	}
	return nil
}

func runLive(args []string) error {
	fs := flag.NewFlagSet("live", flag.ContinueOnError)
	cfg := fs.String("config", "remedy.yaml", "配置文件")
	at := fs.String("at", "", "上线的时刻(RFC3339; 默认 = 现在)")
	// the incident id may come before or after the flags
	var id string
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if id == "" && fs.NArg() > 0 {
		id = fs.Arg(0)
	}
	if id == "" {
		return errors.New("usage: remedy live <事件> [--at RFC3339] --config remedy.yaml")
	}
	t := time.Now()
	if *at != "" {
		var err error
		if t, err = time.Parse(time.RFC3339, *at); err != nil {
			return fmt.Errorf("--at: %w", err)
		}
	}
	c, err := server.LoadConfig(*cfg)
	if err != nil {
		return err
	}
	if wiring.Store == nil {
		return errors.New("store is not wired in this build")
	}
	st, err := wiring.Store(c)
	if err != nil {
		return err
	}
	defer st.Close()
	inc, err := server.SetLive(context.Background(), st, id, t)
	if err != nil {
		return err
	}
	fmt.Printf("%s: 上线时刻 %s(状态 %s),效果确认从这时开始算\n", inc.ID, inc.LiveAt.Format(time.RFC3339), inc.State)
	return nil
}

// loadSymptoms reads symptom/v1 JSON (one object or an array). Missing identity fields are filled
// the way the intake does: fingerprint from kind + target, id from fingerprint + start.
func loadSymptoms(path string) ([]contract.Symptom, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var ss []contract.Symptom
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '[' {
		err = json.Unmarshal(t, &ss)
	} else {
		var s contract.Symptom
		err = json.Unmarshal(t, &s)
		ss = []contract.Symptom{s}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i := range ss {
		s := &ss[i]
		if s.Kind == "" || s.StartsAt.IsZero() {
			return nil, fmt.Errorf("%s: symptom %d: kind and starts_at are required", path, i)
		}
		if s.Schema == "" {
			s.Schema = contract.SchemaSymptom
		}
		if s.Source == "" {
			s.Source = "manual"
		}
		if s.Fingerprint == "" {
			s.Fingerprint = intake.Fingerprint("kind="+s.Kind, s.Target)
		}
		if s.ID == "" {
			s.ID = intake.SymptomID(s.Fingerprint, s.StartsAt)
		}
	}
	return ss, nil
}
