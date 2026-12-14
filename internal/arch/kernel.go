// Package arch: the architecture checks of the kernel (architecture v2 §3, §8): which code is the kernel, how big it
// may grow, and which way its imports may point. The kernel is defined here and nowhere else.
package arch

// KernelLimit: the kernel's size budget in non-test lines (architecture v2 §11: 3000). Over it the size check warns;
// it does not fail yet.
const KernelLimit = 3000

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
	{Dir: "internal/server", Files: []string{"server.go", "admission.go", "cascade.go", "concurrent.go", "escalate.go", "correlate.go"}},
	{Dir: "internal/decide"},
	{Dir: "internal/diagnose"},
	{Dir: "internal/verify"},
}

// Plugins: packages (and everything under them) the kernel must not import: evidence collection, diagnosis methods,
// model calls, fixers, forges, sources. They talk to the kernel through internal/port, internal/contract and the
// kernel's own small interfaces.
var Plugins = []string{
	"internal/ai",
	"internal/context",
	"internal/deploc",
	"internal/diffdx",
	"internal/fixer",
	"internal/forge",
	"internal/source",
	"internal/obsgap",
	"internal/learn",
	"internal/scan",
	"internal/runbook",
}

// KnownDebt: kernel → plugin imports that exist today and are still to be moved out ("<kernel dir>/<file> → <plugin
// package>"). The dependency check fails on any import not listed here, and on a listed one that is gone (so the list
// only shrinks).
var KnownDebt = map[string]string{
	"internal/verify/health.go → internal/source/prometheus": "the workload health check reads Prometheus vectors",
	"internal/server/server.go → internal/ai":                "the drift reconciliation after a diagnosis",
	"internal/server/escalate.go → internal/ai":              "AI escalation configuration",
	"internal/diagnose/cases.go → internal/source/casesrc":   "the offline case harness",
	"internal/diagnose/diagnose.go → internal/ai":            "rule fix templates and the accuracy-gate helpers",
}
