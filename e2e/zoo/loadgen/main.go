// Command loadgen: the zoo's synthetic users. Open-loop constant rate per target (requests are started on a ticker
// whether or not earlier ones finished, up to -inflight), so a slow service sees the same arrival rate a real one
// would. Prints one line per -report interval: sent, ok, 5xx, errors, dropped (inflight limit).
//
//	loadgen -t 'GET http://web.storefront-zoo:8080/ 4' -t 'POST http://web.storefront-zoo:8080/orders 0.5 {"amount":1200}'
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type target struct {
	method, url, body string
	rps               float64
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, "; ") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

func parse(s string) (target, error) {
	f := strings.SplitN(strings.TrimSpace(s), " ", 4)
	if len(f) < 3 {
		return target{}, fmt.Errorf("target %q: want METHOD URL RPS [BODY]", s)
	}
	rps, err := strconv.ParseFloat(f[2], 64)
	if err != nil || rps <= 0 {
		return target{}, fmt.Errorf("target %q: bad rps", s)
	}
	t := target{method: f[0], url: f[1], rps: rps}
	if len(f) == 4 {
		t.body = f[3]
	}
	return t, nil
}

func main() {
	var ts multi
	flag.Var(&ts, "t", "METHOD URL RPS [BODY] (repeatable)")
	inflight := flag.Int("inflight", 256, "max requests in flight per target")
	timeout := flag.Duration("timeout", 5*time.Second, "per request")
	report := flag.Duration("report", 30*time.Second, "stats interval")
	flag.Parse()
	if env := os.Getenv("LOADGEN_TARGETS"); env != "" { // one target per line
		for _, l := range strings.Split(env, "\n") {
			if strings.TrimSpace(l) != "" {
				ts = append(ts, l)
			}
		}
	}
	if len(ts) == 0 {
		log.Fatal("no targets (-t or LOADGEN_TARGETS)")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	// a new connection per request: kept-alive connections would pin the load to the pods that existed first (a
	// scale-out would get no traffic)
	client := &http.Client{Timeout: *timeout, Transport: &http.Transport{DisableKeepAlives: true}}
	var sent, ok, s5xx, errs, dropped atomic.Int64
	for _, s := range ts {
		t, err := parse(s)
		if err != nil {
			log.Fatal(err)
		}
		sem := make(chan struct{}, *inflight)
		go func() {
			tick := time.NewTicker(time.Duration(float64(time.Second) / t.rps))
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				select {
				case sem <- struct{}{}:
				default:
					dropped.Add(1)
					continue
				}
				sent.Add(1)
				go func() {
					defer func() { <-sem }()
					var body io.Reader
					if t.body != "" {
						body = bytes.NewBufferString(t.body)
					}
					req, _ := http.NewRequestWithContext(ctx, t.method, t.url, body)
					if t.body != "" {
						req.Header.Set("Content-Type", "application/json")
					}
					resp, err := client.Do(req)
					if err != nil {
						errs.Add(1)
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					switch {
					case resp.StatusCode >= 500:
						s5xx.Add(1)
					default:
						ok.Add(1)
					}
				}()
			}
		}()
	}
	log.Printf("loadgen: %s", ts.String())
	tick := time.NewTicker(*report)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			log.Printf("sent=%d ok=%d 5xx=%d errors=%d dropped=%d", sent.Load(), ok.Load(), s5xx.Load(), errs.Load(), dropped.Load())
		}
	}
}
