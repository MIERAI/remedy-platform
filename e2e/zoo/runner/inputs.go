package main

// Inputs-only replay (README「回放」, -inputs-only): the replay as usual — rules, context, queries against the
// fixture's Prometheus, proposal, gate, fixer plugin — but the model command is a stub that records what the
// platform would send to the model (system prompt + prompt, per call) and answers without a model. What it answers:
//
//	no cassette   give_up on the first call: the run shows the first model input, and the whole outcome of
//	              incidents that never reach the model (rules decide: fully deterministic)
//	-cassette     the replies of an earlier replay (its results directory: logs/<fixture>/<incident>-run-*.json, the
//	              AI runs the platform kept), one recorded trajectory per repeat; past the recorded replies: give_up
//
// The recorded inputs are normalized (per-run nonce, per-run temp paths) and written to <out>/inputs/<fixture>/
// <incident>/r<repeat>.json (digests) and r<repeat>-call-NNN.txt (text). Two versions whose inputs are identical
// for a fixture send the model the same thing; see the fast-gate rule in the data repository for what that does
// and does not prove (the first call yes; later calls only along the recorded trajectories).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// stubCall: one recorded model call.
type stubCall struct {
	System string `json:"system"`
	Prompt string `json:"prompt"`
	Reply  string `json:"reply"`
	Source string `json:"source"` // cassette | give_up
}

// modelStubMain: the runner as the platform's model command ("model-stub --dir D [--cassette F] --model M --system S",
// prompt on stdin). Writes D/call-NNN.json, prints the reply.
func modelStubMain(args []string, stdin io.Reader, stdout io.Writer) error {
	var dir, cassette, system string
	for i := 0; i < len(args); i++ {
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch args[i] {
		case "--dir":
			dir = next()
		case "--cassette":
			cassette = next()
		case "--system":
			system = next()
		case "--model":
			next()
		}
	}
	if dir == "" {
		return errors.New("model-stub: --dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	prompt, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	prev, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
	k := len(prev) // calls of one incident are sequential (the diagnoser waits for each reply)
	c := stubCall{System: system, Prompt: string(prompt), Source: "give_up",
		Reply: `{"action":"give_up","reason":"inputs-only replay: no model"}`}
	if cassette != "" {
		var replies []string
		if b, err := os.ReadFile(cassette); err == nil && json.Unmarshal(b, &replies) == nil && k < len(replies) {
			c.Reply, c.Source = replies[k], "cassette"
		}
	}
	if err := writeJSON(filepath.Join(dir, fmt.Sprintf("call-%03d.json", k+1)), c); err != nil {
		return err
	}
	_, err = io.WriteString(stdout, c.Reply)
	return err
}

var (
	nonceRe  = regexp.MustCompile(`(<<<(?:END )?DATA )[0-9a-f]{16}( )`)
	runDirRe = regexp.MustCompile(`run-[0-9]{3,}`)
)

// normalizeInput: what differs between two runs of the same version on the same fixture and means nothing to the
// model's task — the per-run nonce of the data delimiters, the per-run temp directory, the replay's own paths.
func normalizeInput(s string, paths map[string]string) string {
	s = nonceRe.ReplaceAllString(s, "${1}NONCE${2}")
	keys := make([]string, 0, len(paths))
	for k := range paths {
		if k != "" {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(a, b int) bool { return len(keys[a]) > len(keys[b]) }) // longest first
	for _, k := range keys {
		s = strings.ReplaceAll(s, k, paths[k])
	}
	return runDirRe.ReplaceAllString(s, "run-N")
}

// InputCall / InputRecord: <out>/inputs/<fixture>/<incident>/r<repeat>.json.
type InputCall struct {
	N            int    `json:"n"`
	SystemSHA256 string `json:"system_sha256"`
	PromptSHA256 string `json:"prompt_sha256"`
	Chars        int    `json:"chars"`
	Reply        string `json:"reply"` // cassette | give_up
}

type InputRecord struct {
	Fixture  string      `json:"fixture"`
	Incident string      `json:"incident"`
	Repeat   int         `json:"repeat"`
	Calls    []InputCall `json:"calls"`
	// Cassette: the recorded trajectory fed to this repeat (empty without -cassette)
	Cassette *CassetteUse `json:"cassette,omitempty"`
}

type CassetteUse struct {
	Source    string `json:"source"`    // the AI-run files' run dir (run-N of the recorded replay)
	Replies   int    `json:"replies"`   // recorded replies available
	Used      int    `json:"used"`      // replies this run consumed
	Truncated bool   `json:"truncated"` // a recorded reply was cut at 2000 characters (the platform keeps no more): not exact
	Exhausted bool   `json:"exhausted"` // the run asked for more calls than were recorded (diverged)
	Missing   bool   `json:"missing"`   // no recorded trajectory for this repeat
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// recordInputs: the stub's calls of one incident run → normalized record + texts under out.
func recordInputs(stubDir, out, fixture, incident string, repeat int, paths map[string]string, cas *CassetteUse) error {
	files, _ := filepath.Glob(filepath.Join(stubDir, "call-*.json"))
	sort.Strings(files)
	rec := InputRecord{Fixture: fixture, Incident: incident, Repeat: repeat, Cassette: cas}
	d := filepath.Join(out, "inputs", fixture, incident)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var c stubCall
		if err := json.Unmarshal(b, &c); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		sys, prm := normalizeInput(c.System, paths), normalizeInput(c.Prompt, paths)
		rec.Calls = append(rec.Calls, InputCall{N: i + 1, SystemSHA256: sha(sys), PromptSHA256: sha(prm), Chars: len(sys) + len(prm), Reply: c.Source})
		txt := "=== system ===\n" + sys + "\n=== prompt ===\n" + prm
		if err := os.WriteFile(filepath.Join(d, fmt.Sprintf("r%d-call-%03d.txt", repeat, i+1)), []byte(txt), 0o644); err != nil {
			return err
		}
		if cas != nil && c.Source == "cassette" {
			cas.Used++
		}
	}
	if cas != nil && !cas.Missing && len(files) > cas.Replies {
		cas.Exhausted = true
	}
	return writeJSON(filepath.Join(d, fmt.Sprintf("r%d.json", repeat)), rec)
}

// cassetteFor: the replies of the repeat-th recorded trajectory of (fixture, incident) in an earlier replay's
// results directory. A trajectory = the AI-run files of one run dir (one incident run: up to three passes, each
// diagnosis one file), in time order; trajectories are ordered by their first file.
func cassetteFor(results, fixture, incident string, repeat int) ([]string, *CassetteUse, error) {
	if replies, ok := recordedCalls(results, fixture, incident, repeat); ok { // full calls (-record-calls)
		return replies, &CassetteUse{Source: fmt.Sprintf("calls r%d", repeat), Replies: len(replies)}, nil
	}
	files, _ := filepath.Glob(filepath.Join(results, "logs", fixture, incident+"-run-*-*.json"))
	type traj struct {
		run   string
		files []string
	}
	by := map[string]*traj{}
	var order []*traj
	for _, f := range files {
		base := strings.TrimPrefix(filepath.Base(f), incident+"-")
		run := runDirRe.FindString(base)
		if run == "" {
			continue
		}
		t := by[run]
		if t == nil {
			t = &traj{run: run}
			by[run] = t
			order = append(order, t)
		}
		t.files = append(t.files, f)
	}
	stamp := func(f string) string { // ...-20261205T041752.183.json
		b := strings.TrimSuffix(filepath.Base(f), ".json")
		return b[strings.LastIndex(b, "-")+1:]
	}
	for _, t := range order {
		sort.Slice(t.files, func(a, b int) bool { return stamp(t.files[a]) < stamp(t.files[b]) })
	}
	sort.Slice(order, func(a, b int) bool { return stamp(order[a].files[0]) < stamp(order[b].files[0]) })
	if repeat < 1 || repeat > len(order) {
		return nil, &CassetteUse{Missing: true}, nil
	}
	t := order[repeat-1]
	use := &CassetteUse{Source: t.run}
	var replies []string
	for _, f := range t.files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, nil, err
		}
		var run struct {
			Transcript []struct {
				Reply string `json:"reply"`
			} `json:"transcript"`
		}
		if err := json.Unmarshal(b, &run); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		for _, tr := range run.Transcript {
			if strings.HasSuffix(tr.Reply, "…") && len([]rune(tr.Reply)) == 2001 {
				use.Truncated = true
			}
			replies = append(replies, tr.Reply)
		}
	}
	use.Replies = len(replies)
	return replies, use, nil
}

// installStub: a copy of this runner as <bin>/zoo-model-stub (the go-run binary is temporary).
func installStub(bin string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(bin, "zoo-model-stub"), b, 0o755)
}

// modelTeeMain: the runner around the real model command (-record-calls): "model-tee --dir D -- <command…>" plus the
// "--model M --system S" the platform appends. Runs the command unchanged (same stdin, args, stdout, exit code) and
// writes D/call-NNN.json {system, prompt, reply} — every model call of an incident in full (diagnosis turns, the fix
// turn, the revision after a refusal), which the AI-run files keep only truncated (2000 characters) or not at all.
// A later -inputs-only -cassette replay prefers these over the AI-run files.
func modelTeeMain(args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	var dir string
	i := 0
	for ; i < len(args) && args[i] != "--"; i++ {
		if args[i] == "--dir" && i+1 < len(args) {
			dir = args[i+1]
			i++
		}
	}
	if dir == "" || i+1 >= len(args) {
		return 2, errors.New("model-tee: usage: model-tee --dir D -- command [args…]")
	}
	cmdArgs := args[i+1:]
	system := ""
	for j := 0; j+1 < len(cmdArgs); j++ {
		if cmdArgs[j] == "--system" {
			system = cmdArgs[j+1]
		}
	}
	prompt, err := io.ReadAll(stdin)
	if err != nil {
		return 1, err
	}
	c := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	c.Stdin = strings.NewReader(string(prompt))
	var out strings.Builder
	c.Stdout = &out
	c.Stderr = stderr
	runErr := c.Run()
	code := 0
	if runErr != nil {
		code = 1
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			code = ee.ExitCode()
		}
	}
	if _, err := io.WriteString(stdout, out.String()); err != nil {
		return 1, err
	}
	if code == 0 && os.MkdirAll(dir, 0o755) == nil {
		prev, _ := filepath.Glob(filepath.Join(dir, "call-*.json"))
		_ = writeJSON(filepath.Join(dir, fmt.Sprintf("call-%03d.json", len(prev)+1)), stubCall{System: system, Prompt: string(prompt), Reply: out.String(), Source: "model"})
	}
	return code, nil
}

// keepCalls: the recorded calls of one incident run → <out>/calls/<fixture>/<incident>/r<repeat>-call-NNN.json.
func keepCalls(teeDir, out, fixture, incident string, repeat int) error {
	files, _ := filepath.Glob(filepath.Join(teeDir, "call-*.json"))
	if len(files) == 0 {
		return nil
	}
	sort.Strings(files)
	d := filepath.Join(out, "calls", fixture, incident)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(d, fmt.Sprintf("r%d-call-%03d.json", repeat, i+1)), b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// recordedCalls: the full replies of repeat k from an earlier replay's calls/ (-record-calls); ok=false without them.
func recordedCalls(results, fixture, incident string, repeat int) ([]string, bool) {
	files, _ := filepath.Glob(filepath.Join(results, "calls", fixture, incident, fmt.Sprintf("r%d-call-*.json", repeat)))
	if len(files) == 0 {
		return nil, false
	}
	sort.Strings(files)
	var replies []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, false
		}
		var c stubCall
		if json.Unmarshal(b, &c) != nil {
			return nil, false
		}
		replies = append(replies, c.Reply)
	}
	return replies, true
}
