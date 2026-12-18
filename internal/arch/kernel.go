// Package arch: the architecture checks of the kernel (architecture v2 §3, §8): which code is the kernel, how big it
// may grow, and which way its imports may point. The kernel is defined here and nowhere else.
package arch

// KernelLimit: the kernel's size budget in non-test lines (architecture v2 §11: 5000; 3000 → 4000 on 2026-12-14, → 5000
// on 2026-12-15). Over it the size check fails (2026-12-17, A6); CI runs it as a named step.
const KernelLimit = 5000

// Module: the module path.
const Module = "github.com/MIERAI/remedy-platform"

// KernelPackage: one package of the kernel. Files: only these files of it are the kernel (the package also holds
// wiring / plugin glue); nil = every non-test file of the package.
type KernelPackage struct {
	Dir   string
	Files []string
}

// Kernel: every package (or part of one) that is the kernel — what each incident passes through and what keeps it
// safe: the loop's scheduling of the pipeline, the decision and safety rules, the orchestration of diagnosers with
// the accuracy gate, the verification gate.
var Kernel = []KernelPackage{
	{Dir: "internal/server", Files: []string{"server.go", "admission.go", "locks.go", "restart.go", "concurrent.go", "supervise.go"}}, // cascade.go: the admission policy's glue
	{Dir: "internal/supervise"}, // supervision of the plugin calls (§3 item 2)
	{Dir: "internal/admission"}, // the intake extension point's admission (§4 进口)
	{Dir: "internal/pipeline"},  // the chaining of the diagnosis stages (§3 item 1, §4)
	{Dir: "internal/decide"},
	{Dir: "internal/policy", Files: []string{"check.go"}},      // the safety gate before every proposal (A3); lab.go: load-time checks
	{Dir: "internal/diagnose", Files: []string{"diagnose.go"}}, // rules.go, stages.go: the rule / model / function stages; cases.go: the offline case harness
	{Dir: "internal/verify", Files: []string{"verify.go", "checks.go", "sanity.go"}}, // discriminate.go: the cure / discriminating checks; hold.go: the hold-state stores
}

// Plugins: packages (and everything under them) the kernel must not import: evidence collection, diagnosis methods,
// model calls, fixers, forges, sources. They talk to the kernel through internal/port, internal/contract and the
// kernel's own small interfaces.
var Plugins = []string{
	"internal/ai",
	"internal/axisrules",
	"internal/cascade",
	"internal/deadletter",
	"internal/context",
	"internal/deploc",
	"internal/diffdx",
	"internal/recentcommit",
	"internal/fixer",
	"internal/forge",
	"internal/source",
	"internal/verifycheck",
	"internal/obsgap",
	"internal/learn",
	"internal/scan",
	"internal/runbook",
	"internal/knowledge",
}

// KnownDebt: kernel → plugin imports that exist today and are still to be moved out ("<kernel dir>/<file> → <plugin
// package>"). The dependency check fails on any import not listed here, and on a listed one that is gone (so the list
// only shrinks).
var KnownDebt = map[string]string{
	"internal/diagnose/diagnose.go → internal/axisrules": "Engine.Fixes (the dated switch group the rule stage reads)",
	"internal/diagnose/diagnose.go → internal/ai":        "the accuracy-gate helpers (AllowDiagnosis, GateMitigation)",
}
