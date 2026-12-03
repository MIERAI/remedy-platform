# Diagnosis report inc-20261203-abcdef (report only)

## Symptom

- Kind: `crash-loop`
- Target: k8s-workload / storefront-zoo / worker
- Summary: KubePodCrashLooping firing on storefront-zoo/worker
- Started: 2026-12-03T01:00:00Z (every query runs at this instant)
- Source: prometheus; symptom s1, fingerprint `fp`
- Alert labels: `alertname=KubePodCrashLooping`

## Conclusion

- Diagnosed by: AI (m)
- Cause: limit too low
- Category: `resource_limit_misconfiguration`, fix layer: L1 resources and configuration
- Model self-reported confidence: 0.90 (for reference only; trust comes from the re-check below and the accuracy gate)

## Evidence (the platform re-ran every query; values reported by the model are not trusted)

### Hypothesis 0: limit too low — passed

| Query | Expect | Re-check result | Holds |
|---|---|---|---|
| `q1` | `== 137` | 137 | ✓ |

### Hypothesis 1: leak — failed

| Query | Expect | Re-check result | Holds |
|---|---|---|---|
| `q2` | `> 0` | (empty) (empty) | ✗ |

## What the platform would do outside report-only mode

**Step 1: mitigate** (restore service first without closing the incident; the best outcome is "mitigated", never "resolved")

- Operation: `gitops/set-resources` (limits.memory=40Mi)
- Why: w
- In PR mode: this mitigation PR comes first (merged after human review), verified over a short window after rollout
- How the mitigation is confirmed: the default condition from `verify.mitigation` (none configured → no mitigation PR)

**Step 2: the root-cause fix**

Propose a fix (applied by the fixer plugin `gitops`, opened as a PR for human review, never merged automatically):

- Operation: `set-resources`
- limits.memory: `40Mi`
- Accuracy gate: open (gate)
- Fixes ruled out: a; b
- How the fix is confirmed after merge: within 12m, `q3` == 0 held for 2m

## Why report only

- Configured as `mode: report-only`: the platform only takes symptoms, diagnoses (rules + AI) and records; it never calls the proposer or the fixer plugins, opens no PR and writes no comment. Read-only toward the observed system.
- Note from the diagnosis: gate

## Please label

Was the diagnosis right? Write `human: correct | incorrect` in this incident's outcome file in the ledger (the accuracy gate counts only labeled samples).
