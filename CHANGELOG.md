# Changelog

## Unreleased

- Burst scan (design §6.18, `cascade.burst_scan`, on by default with an alerts source): when ≥ 3 service-level
  incidents open in a namespace within the cascade window and none of the open incidents is a root candidate (the
  faulted workload raised no alert, e.g. a database that only throttles), one read-only scan of the namespace's
  workloads for resource saturation (CPU throttling ≥ 0.5, restarts / OOMKilled in 15m, memory ≥ 0.9 of the limit,
  unavailable replicas). Each saturated workload becomes a synthetic root-candidate incident (kind
  `resource-saturation`, source `platform-scan`) with the signals and queries as its evidence (AI document
  `saturation`); it is ordered first and holds like any root, and is resolved when the scan no longer finds the
  saturation. A burst with healthy workloads opens nothing. ITBench feedback (s46).
- Cascades: a held incident whose root concluded without a fix the platform will land (report-only, manual, no-fix)
  no longer waits out the hold timeout — it is explained by the root at once: a platform diagnosis (`by: cascade`)
  with the root's category and target, "pending the root's manual fix", no model call, state no-fix. It is opened
  again and diagnosed on its own when the root closes (or was fixed / mitigated once) while its own alert still
  fires, or when it still fires `cascade.explained_timeout` (default 30m) after it opened (an independent fault is
  not hidden for ever; it then gets the root as context). An incident diagnosed after a hold timeout gets the open root's conclusion as the document `cascade_root`.
  A report-only root counts in PR mode too (as long as its alert fires): before, only report-only mode let a
  report-only root hold, so a PR-mode caller was never held. The links are in the stored incident
  (`symptom.annotations`: `remedy.held_by`, `remedy.explained_by`; diagnosis `by: cascade`). AIOpsLab feedback
  (assign_node).
- Continuous admission (design §6.18): a pass's diagnoses are no longer one batch. Workers pull from a root-first
  queue that a re-scan of the alerts rebuilds every `diagnosis.rescan` (default 20s) while diagnoses run: a root
  candidate that fires mid-pass goes ahead of every symptom incident not yet started and holds those of its namespace
  and window; in-flight diagnoses are not cancelled. `diagnosis.pass_max` (30m) is a hard bound on a pass's
  diagnoses (bounds `remedy once`): no admission after it, and diagnoses still running are cancelled and retried on
  the next pass. Between passes `serve` re-scans every `rescan` too and starts the next pass at once when an
  alert has no open incident. ITBench feedback (s20: the root's not-ready alert waited 16 minutes behind a pass).
- Cascades: a pod-not-ready incident whose pods all run and only fail readiness (`remedy_k8s_readiness_only`, read at
  intake with one `kubectl get` when `kube_state` is configured) can be the effect of a failing dependency — it is
  ordered and held like a service-level symptom; pods that cannot run (Pending, unschedulable, image, crash loop)
  stay root candidates. AIOpsLab feedback (a caller's probe incident was not held behind the unschedulable callee).
- Chronic alerts are weak root candidates (`context/alerthistory`, `intake.alerts.history`, on by default): when an
  alert incident opens, the share of the 6h before its start (minus 15m) in which the same alert fired, and whether
  the rule's expression for this alert's series is now ≥ 2× its median while firing (step change). Chronic (≥ 0.5) and
  not worse: ordered after fresh root candidates (service-level ones last), holds nothing, flagged "pre-existing" in
  the report, and the AI gets an `alert_history` document. A chronic alert that clearly got worse stays a normal
  candidate. ITBench feedback (s58).
- Drift sees out-of-band additions (`kubestate/drift_owned.go`): behaviour fields (replicas the repository does not
  declare, set by hand through the scale subresource or an edit — e.g. scaled to 0 — unless an HPA scales the workload;
  pod-template nodeSelector, affinity,
  tolerations; per container image, env per variable, resources per quantity, probes; an undeclared container;
  Service selector and undeclared ports) written by a field manager other than the gitops applier
  (`kube_state.appliers`; `ignore_managers` for the cluster's own writers) are drift and eligible for resync, also
  when the repository does not declare them. Not drift: subresource writes (HPA-owned replicas), defaulted fields,
  webhook additions recorded under the applier. AIOpsLab feedback (a nodeSelector added live was invisible).
- Category `auth_credential_failure` (L1, report-only): credentials rejected (wrong, expired, rotated user / password /
  token / certificate). No automatic fix or mitigation — a model's fix for it is ignored and the diagnosis names the
  human action (check or restore the credentials; the platform never sees secret values). Rule `auth-failure-manual`
  now concludes it instead of `crash_loop_bad_config`; configuration errors unrelated to credentials stay
  `crash_loop_bad_config` (negative case `logs-config-error-crash`, AuthPattern test). AIOpsLab feedback.
- Cascades (design §6.18): open incidents are diagnosed likely-root first (object-state symptoms before pure
  service-level ones, a known dependency before its callers, earlier onset first). `cascade:` (hold on by default):
  a pure service-level incident waits while an open root candidate of the same namespace started within `window`
  (15m); its alert clearing meanwhile closes it as resolved by that root without a model call; the root ending or
  `hold_timeout` (10m from creation) releases it to a normal diagnosis. `diagnosis.workers` (default 1): concurrent
  diagnoses; the steps after a diagnosis (ledger, reports, fixtures) are serialized, each diagnosis's model calls are
  attributed through its own context, and proposals keep a per-object lock (one change in flight per object).
- `proposal.target` is the object the change edits (`propose.ChangedTarget`): a resync of another object (fields
  kind / name — e.g. a drifted Service while the symptom is on its caller) targets that object in the symptom's
  namespace and repository; the proposal id, the PR text and the fixer's target follow it. Every other change keeps the
  symptom's target. AIOpsLab feedback (a resync PR changing a Service carried the caller as its target).
- **Contract version 1.1** (`contract.ContractVersion`; every `contracts/*.schema.json` states it in `$comment`).
  Additive only — the wire schema ids stay `symptom/v1`, `diagnosis/v1`, `outcome/v1`, `rule/v1`:
  - `outcome.verified` (optional): the checks the verifier actually ran (symptom, workload health, cause, regression
    watch), so a "resolved" can be told apart from "the alert went quiet".
  - `outcome.state` gets the value `regressed`: after the fix went live the namespace got worse (new alerts held for
    the hold window); the incident is re-diagnosed and a revert of the fix is proposed.
  - `diagnosis.target` and `rule.target` (optional): the entity the cause is in when it is not the symptom's target.
  - Symptom annotations `remedy.eval_at` / `remedy.eval_pinned` (in the existing free-form `annotations` map).

  **Older consumers**: ignore unknown fields, and treat an unknown `outcome.state` (for a 1.0 consumer: `regressed`)
  as **unresolved** — the incident is not closed, the fix does not count as effective, nothing is captured as a
  finished case. The platform's own readers follow the same rule: op precision counts `regressed` as a not-effective
  sample, the ledger recognises `-regressed` branches and names the state.

- gitops `restore-probe` / template `restore-probe` (probe_misconfiguration): put one probe back to the environment's
  last different revision, found by rendering the repository's history, written as a set-probe of this environment
  only (timings the old probe did not set get Kubernetes defaults). A probe the old revision lacked, a non-httpGet one
  or a shallow clone is refused. ITBench feedback; not yet evaluated in the zoo.
- `deploy/alerts/kube-scaled-to-zero.yaml`: alert KubeDeploymentScaledToZero — a Deployment at 0 replicas that was
  above 0 within the last hour and has a same-named Service (KubeDeploymentReplicasMismatch is quiet at desired =
  available = 0). Intentionally idle (0 for over an hour) or Service-less Deployments do not alert. Applied by the zoo
  on up / start. AIOpsLab feedback.
- `diagnosis.target` / rule `target`: the entity the cause is in when it is not the symptom's target (a misrouting
  Service, a drifted dependency), recorded with every diagnosis and shown in reports — report-only consumers no longer
  see only the symptom's service (AIOpsLab feedback). Set by drift-resync, service-misrouted, service-port-suspect and
  by the platform-built resync of an AI config_drift conclusion.
- gitops rollback restores the whole previous image reference of a kustomize `images:` entry (newName, newTag,
  digest), not only the tag: a bad release that also changed the repository kept the wrong repository (found via the
  ITBench benchmark). Helm values still roll back the tag key only.
- kube_state: a Service targetPort that only disagrees with the pods' DECLARED ports while its endpoints are Ready is
  `port_suspect`, informational (declared container ports are documentation; found via the AIOpsLab benchmark, where
  such a harmless mismatch pulled every diagnosis to the wrong Service). Only an unresolvable named targetPort stays
  `port_mismatch`. New rule `service-port-suspect`: a suspect port AND the workload's requests collapsed (< 10% of
  30 minutes before). One counter-example and one hit case.
- Fault zoo: one shared lock (`$W/zoo.lock`) for every `zoo.sh` command that changes the cluster (up, run, start, stop,
  lanes, down); a busy lock is waited for (`ZOO_LOCK_TIMEOUT`), then exit 75. The scheduled eval runs "when idle": the
  LaunchAgent checks every 30 minutes and starts a full eval only when the lock is free and main has an unevaluated
  commit or the last eval is older than 24h (no start window, no 08:00 cutoff, no GPU-sharing wait). Each run records
  `run.json` (model, commit, start, end, status, trigger); a second run on the same day gets `zoo/<date>/eval-<HHMM>/`.
- Logs as evidence (design §6.17, `logs:`): read-only `kubectl logs` of the target's containers (last N lines, the
  previous instance when it restarted, up to 3 pods), secrets-like strings redacted before anything leaves the source.
  The AI may query `logs:<ns>/<workload>[/<container>]:grep:<regex>`; a hypothesis whose holding claims are all log
  claims is still never accepted. The document `logs` only when a container restarted / waits / logged errors. Rule
  `auth-failure-manual`: authentication-failure lines AND a metric / state fact → report-only, a human checks the
  credentials.
- Drift and resync (design §6.16): with `kube_state` and `workload_spec`, the live objects of the namespace are compared
  field by field with the gitops repository's rendered environment (replicas unless an HPA scales them, images,
  resources by value, probe paths / ports, Service selector / targetPort, missing objects); recent drift becomes
  labels and a `k8s_state` line. Rule `drift-resync` (exactly one object drifted shortly before the symptom, alert still
  firing → `config_drift` L1) proposes gitops `resync`: an inline patch adding `remedy.io/resync: <id>` to that object
  so the gitops controller re-applies the declared state on merge. Category `config_drift` in the AI vocabulary; its fix
  is built by the platform from the drift labels. Five synthetic cases.
- Context `siblings` (design §6.15): error counters rising and throughput collapsing in the OTHER workloads of the
  symptom's namespace, found by configurable name patterns (infrastructure counters excluded), per workload from the
  pod name, at fixed times (evaluation time / start − 15m). Labels always; the AI document `siblings` only when some
  other workload shows trouble.
- Verification checks the workload's health (design §6.3, `verify.workload_health`, on with `verify.trigger`): a root
  fix of a Kubernetes workload is resolved only when, besides its verify query and the triggering alert, the workload
  has no container restarts since the fix went live, no container waiting in a failure state and no other alert
  firing for its pods or itself. Symptom gone but the workload still unhealthy for the hold window → `mitigated`
  (partly fixed), re-diagnosed with the observed symptoms (a CPU fix that cleared CPUThrottlingHigh while the same
  container crash-looped on a too-low memory limit was recorded resolved).
- `outcome.verified` records which checks held at `resolved` (symptom, trigger, cause, workload_health). Regression
  fixtures take `verified-resolved` as an answer only when the check went beyond the symptom (cause signal or
  workload health); older verified-resolved labels show as `needs-recheck` and are not scored.
- Post-merge regression watch (`verify.regression_watch`, on with `verify.trigger`): alerts in the namespace that were
  not firing before the fix went live and hold for the hold window → outcome `regressed`; the incident is
  re-diagnosed and the platform proposes a revert of the fix (gitops `revert`: `git revert` of the commit carrying
  the fix's `# remedy:` marker) as a mitigation, through every mitigation gate.
- Evidence at diagnosis time (design §4.2): the server stamps each diagnosis with an evaluation time
  (`remedy.eval_at`); AI queries and claims are evaluated then instead of at the alert start (a pod-not-ready alert
  starts seconds after the pod, before the fault shows). `"at":"start"` evaluates one query / claim at the alert start
  (a claim about change = the same expression at both). A symptom handed in with `eval_at` (replay, manual) is
  pinned for its first diagnosis, so replays see the live instant. `signals` probe results fall back to the window
  before the evaluation time when none failed before the start.
- Context `kube_state` (read-only `kubectl get`, design §6.14): Pending pods with the scheduler's reason, pods a
  ResourceQuota keeps from being created, init containers that crash or hang, Services whose selector / targetPort
  reach no Ready pod, an HPA at its maxReplicas, recently changed NetworkPolicies and dnsPolicy None — as target labels
  for rules and, only when something is abnormal, as the AI document `k8s_state`.
- Rules `pod-unschedulable`, `pod-create-quota`, `service-misrouted`, `traffic-spike-hpa-max`; `rule/v1` gets `manual`
  (a change no fixer plugin makes: the incident is reported with what a human has to change).
- Output language: `language: zh | ja | en` in remedy.yaml (default zh, unchanged output). Reports, PR titles and
  bodies (fix and mitigation), issue drafts, runbook drafts, diagnosis / gate / verification reasons, the gitops
  plugin's change summaries and the fault zoo summaries come from one catalog (`internal/i18n`); fixer plugins inherit
  it (`REMEDY_LANGUAGE`), the zoo takes `ZOO_LANGUAGE`. With a language set, the AI prompt asks for the model's free
  text in that language; without one the prompt is unchanged.

## v0.1.0 — 2026-12-03

First public release. Experimental.

- The loop: alert intake (Prometheus `ALERTS`, Alertmanager webhook, presets for slo-platform and
  kube-prometheus) → diagnosis (rule catalog first, then an AI model with read-only PromQL, every claim re-checked)
  → proposal (fix layers L0–L4, mitigation track) → one PR per fix (forges: local git, GitHub; never merged by
  remedy) → effect verification (`verify` queries, hold / within windows) → outcome in a private git ledger.
- Modes: `report-only` (reports only, nothing written) and `pr`. `mode` is required — there is no implicit default.
- Accuracy gate per category × model from labeled outcomes; per-operation precision gate; lab-only bypass.
- Fixer plugins: GitOps (kustomize overlays incl. Rollout JSON patches, Helm values; set-resources / set-probe /
  set-replicas / rollback / scale-out), slo-platform definitions, api-factory specs.
- Context: alert rules, recent changes, request rate vs baseline and kubelet probe results, rendered workload spec,
  api-factory manifests.
- Experience: `remedy learn` (rule drafts from confirmed AI diagnoses), regression fixtures from closed incidents,
  horizontal scans after a verified fix, SLI-gap classification, runbook drafts from repeated incidents
  (`remedy runbook`; target = the workload's own repository by default, `runbook.repos` in remedy.yaml).
- Fault zoo (`e2e/zoo`): one-command k3d test bed with 12 scenarios + 18 held-out ones, scoring, replay from
  recorded TSDB copies, two lanes, optional nightly run; model and Ollama endpoint configurable (`ZOO_MODEL`,
  `OLLAMA_URL`, `$REMEDY_ZOO_DIR/zoo.env`).
