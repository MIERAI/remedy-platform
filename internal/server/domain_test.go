package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/ai"
	"github.com/MIERAI/remedy-platform/internal/context/dbstate"
	"github.com/MIERAI/remedy-platform/internal/context/kubestate"
	"github.com/MIERAI/remedy-platform/internal/contract"
	"github.com/MIERAI/remedy-platform/internal/domain"
)

func domainCfgDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	b, err := os.ReadFile("../../eval/discriminate/k8s-lookalike.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lookalike.yaml"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "other.yaml"), []byte("version: 1\ngroups:\n  - {name: disk, family: [x], signals: [y], items: [{before: a, rule_out: b, check: c}]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDomainConfigChecks(t *testing.T) {
	dir := domainCfgDir(t)
	base := strings.Replace(escalateBase, "%URL%", "http://p", 1)
	for name, c := range map[string]string{
		"unknown expert":     "domain: {triage: true, experts: [magic]}\n",
		"twice":              "domain: {triage: true, experts: [code, code]}\n",
		"node without v0.3":  "domain: {triage: true, experts: [node]}\n",
		"missing file":       "domain: {triage: true, experts: [lookalike], checklist: nope.yaml}\n",
		"group of no domain": "domain: {triage: true, experts: [lookalike], checklist: other.yaml}\n",
		"bad mode":           "domain: {triage: true, experts: [lookalike], checklist: lookalike.yaml, mode: sometimes}\n",
	} {
		if _, err := loadCfg(t, dir, base+c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	noAI := strings.Replace(base, "ai:\n", "", 1)[:strings.Index(base, "ai:")]
	if _, err := loadCfg(t, dir, noAI+"domain: {triage: true, experts: [code]}\n"); err == nil {
		t.Error("domain without ai accepted")
	}
	for name, c := range map[string]string{
		"off without ai":         noAI + "domain: {enabled: false}\n",
		"defaults":               base + "domain: {triage: true}\n",
		"built-in checklist":     base + "domain: {experts: [lookalike, network]}\n",
		"off with a bad section": base + "domain: {enabled: false, experts: [magic]}\n",
	} {
		if _, err := loadCfg(t, dir, c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The built-in checklist is the repository's eval/discriminate/k8s-lookalike.yaml (the one source, embedded).
func TestDomainBuiltinChecklist(t *testing.T) {
	b, err := os.ReadFile("../../eval/discriminate/k8s-lookalike.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != string(builtinChecklist) {
		t.Fatal("the built-in checklist differs from eval/discriminate/k8s-lookalike.yaml")
	}
}

func expertNames(de *ai.DomainExperts) string {
	var names []string
	for _, e := range de.Experts {
		names = append(names, e.Name)
	}
	return strings.Join(names, ",")
}

// TestDomainDefaultOn: an ai section without a domain section = domain diagnosis with the default experts (network,
// the look-alike checklists, and node with vocab v0.3), triage on, gate mode.
func TestDomainDefaultOn(t *testing.T) {
	dir := domainCfgDir(t)
	base := strings.Replace(escalateBase, "%URL%", "http://p", 1)
	for vocab, want := range map[string]string{
		"":              "network,image-pull,scheduling,admission-quota",
		"vocab: v0.3\n": "network,image-pull,scheduling,admission-quota,node",
		"vocab: v0.4\n": "network,image-pull,scheduling,admission-quota,node",
	} {
		c, err := loadCfg(t, dir, vocab+base)
		if err != nil {
			t.Fatal(err)
		}
		fb, closeFn, err := c.BuildAI()
		if err != nil {
			t.Fatal(err)
		}
		de := fb.D.Domain
		if de == nil || de.Triage == nil || fb.D.DiscriminateMode != ai.DiscriminateGate {
			t.Fatalf("%q: default not on", vocab)
		}
		if got := expertNames(de); got != want {
			t.Errorf("%q: experts %s, want %s", vocab, got, want)
		}
		// the node expert keeps the configured vocabulary when it has node_component (v0.4 must not fall back to v0.3)
		for _, e := range de.Experts {
			if e.Name == ExpertNode && e.Vocab != c.VocabOf() {
				t.Errorf("%q: node expert vocab %q, configured %q", vocab, e.Vocab, c.VocabOf())
			}
		}
		_ = closeFn()
	}
}

// TestDomainOff: domain: {enabled: false} = the diagnoser exactly as before (no Domain, checklist mode untouched).
func TestDomainOff(t *testing.T) {
	dir := domainCfgDir(t)
	c, err := loadCfg(t, dir, strings.Replace(escalateBase, "%URL%", "http://p", 1)+"domain: {enabled: false}\n")
	if err != nil {
		t.Fatal(err)
	}
	fb, closeFn, err := c.BuildAI()
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if fb.D.Domain != nil || fb.D.DiscriminateMode != "" || fb.D.Discriminate != nil {
		t.Fatalf("off: %+v", fb.D.Domain)
	}
}

func TestDomainOn(t *testing.T) {
	dir := domainCfgDir(t)
	base := strings.Replace(escalateBase, "%URL%", "http://p", 1)
	c, err := loadCfg(t, dir, "vocab: v0.3\n"+base+"domain: {triage: true, experts: [node, lookalike, network, code], checklist: lookalike.yaml}\n")
	if err != nil {
		t.Fatal(err)
	}
	fb, closeFn, err := c.BuildAI()
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	de := fb.D.Domain
	if de == nil || de.Triage == nil || fb.D.DiscriminateMode != ai.DiscriminateGate {
		t.Fatal("domain not wired")
	}
	// code is a no-op on the live platform (no code source)
	if got := expertNames(de); got != "node,image-pull,scheduling,admission-quota,network" {
		t.Fatalf("experts %v", got)
	}
	// the live triage reads the context providers' facts
	s := contract.Symptom{Labels: map[string]string{kubestate.LabelBlockedReason: "image_pull", kubestate.LabelSvcMisrouted: "1"}}
	if got := de.Triage(context.Background(), s); strings.Join(got.Domains, ",") != domain.Image {
		t.Fatalf("triage %v", got.Domains)
	}
	// without triage: the all-experts arm
	c, _ = loadCfg(t, dir, "vocab: v0.3\n"+base+"domain: {triage: false, experts: [node]}\n")
	fb2, closeFn2, err := c.BuildAI()
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn2()
	if fb2.D.Domain == nil || fb2.D.Domain.Triage != nil || len(fb2.D.Domain.Experts) != 1 {
		t.Fatal("all-experts arm")
	}
}

func TestFromSymptom(t *testing.T) {
	for name, tc := range map[string]struct {
		labels map[string]string
		want   string
	}{
		"nothing read":   {map[string]string{kubestate.LabelCreateFailed: "", kubestate.LabelBlockedReason: "none"}, ""},
		"quota":          {map[string]string{kubestate.LabelCreateFailed: "quota", kubestate.LabelCreateQuota: "1"}, domain.Admission},
		"unschedulable":  {map[string]string{kubestate.LabelUnschedulable: "2", kubestate.LabelUnschedulableReason: "taint"}, domain.Scheduling},
		"crash loop":     {map[string]string{kubestate.LabelBlockedReason: "crashloop"}, domain.App},
		"sandbox":        {map[string]string{kubestate.LabelBlockedReason: "sandbox"}, domain.Node},
		"db locks":       {map[string]string{dbstate.LabelLockWaiters: "3", dbstate.LabelLongTx: "1"}, domain.Database},
		"db rule":        {map[string]string{dbstate.LabelRuleAdded: "1"}, domain.Database},
		"alert name":     {map[string]string{"alertname": "KubePodCrashLooping"}, domain.App},
		"slo burn only":  {map[string]string{"alertname": "ErrorBudgetBurn"}, ""},
		"misrouted only": {map[string]string{kubestate.LabelSvcMisrouted: "1", kubestate.LabelSvcMisroutedNames: "api"}, domain.Network},
	} {
		got := domain.Triage(domain.FromSymptom(contract.Symptom{Labels: tc.labels}))
		if strings.Join(got.Domains, ",") != tc.want {
			t.Errorf("%s: %v want %q", name, got.Domains, tc.want)
		}
	}
}
