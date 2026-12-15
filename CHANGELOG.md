# Changelog

## Unreleased

- **Fix: a fix revised after a plugin refusal goes through the allow-list and the repeat-fix limit again (safety bypass B1).** `Server.propose` swapped the model's revised fix / mitigation into the diagnosis after `allowFinal` and `repeatLimit` had already run, so a revision could reach the proposer unchecked — e.g. one that adds fields a human must fill under `action_policy.allow.needs_human: true`. Now the revised diagnosis is checked by `decide.AllowPolicy.Final` and `restart_limit.repeat` before it is proposed; a revised root fix the policy drops ends report-only with the policy's reason (no PR), a revised mitigation the policy stops falls back to the root track. With neither configured nothing changes. Test: `TestRevisedFixRecheckedByAllowList`. Replay gate on a corpus written at 2fd584e: 0 differences (the corpus has no refusal / revision). Kernel 3987 → 4001 lines.
- **Fix: `gate.lab_bypass` and `verify.hold` / `verify.within` need `data_class: synthetic` (safety gap B3).** `action_policy.tier: lab` already needed `lab: true`, `data_class: synthetic` and `mode: pr`; the accuracy-gate bypass and the verify-window overrides needed only `lab: true`, so they loaded on an instance whose `data_class` was unset (= production) or personal. They are now refused at load with a message naming `data_class: synthetic` and the class in use. `horizontal_scan.open_prs` is unchanged (lab: true + mode pr). The zoo configs (`e2e/zoo/remedy.zoo.yaml`, `remedy.zoo.escalate.yaml`) already set `data_class: synthetic`. Replay gate on a corpus written at 2fd584e: 0 differences (its lab variant sets `data_class: synthetic`). Kernel lines unchanged (3987; `lab.go` is not kernel).
- **The `fixes_2026_12_14` parts are platform defaults; the dated group is removed (architecture v2 step 6, switch cleanup 2 of 3; design §6.35).** `origin`, `stray_over_drift`, `drift_memory`, `stray_cluster`, `upstream_facts` and `resync_cause` are always on wherever the config has what each reads (drift parts: `kube_state` + `workload_spec`; `stray_cluster`: `kube_state`; `upstream_facts`: `recent_change` + `workload_spec`). `revert_only_cause` stays opt-in and moves to **`action_policy.revert_only_cause`** (needs `workload_spec`). A config with `fixes_2026_12_14` fails to load with a message pointing to the new name. Zoo: the baseline marker is in `remedy.zoo.yaml` / `remedy.zoo.escalate.yaml` and the runner always commits it; `ZOO_GEN2_FIXES` is refused; **`ZOO_REVERT_ONLY_CAUSE=on`** sets `action_policy.revert_only_cause` (joined to the `ZOO_ACTION_ALLOW` section). Replay gate on corpora written at 2fd584e: 0 differences with the parts all on before, and 0 with them off (no corpus case exercises them); kernel lines unchanged (3987).
- **Removed: `ai.challenge` and `recent_change.config_refs` / `recent_change.facts_only`, with their code (architecture v2 step 6, switch cleanup 1 of 3; design §6.34).** The independent reviewer of the conclusion (#128, second design #129) is gone: in evaluation it blocked 98% of correct conclusions (removed by the user 2026-12-14). The referenced-configuration check and the facts-only recent-change text (#155) are gone: the single-switch examination showed no reduction of overreach. A config that still sets one of these keys fails to load with a message naming the option, that it was removed and why (other unknown keys are still ignored). Gone with them: the origin → unknown step of the referenced-configuration check (`Resolution.ConfigRefs`), its line in the model's text, `ai.Run.Challenges`. Kept: the check itself, now run only when `fixes_2026_12_14.revert_only_cause` is on, for its "only a condition" case (b) (labels `remedy_repo_config_refs` / `remedy_change_config_refs`, `Facts.ConfigRefs`; the origin and the text unchanged); Case (b) now applies only at places where the read configuration can be the cause (startup_config, runtime_config, credentials; never scheduling, image, probe, resources, …) and has its own reason text (`ai.revert-only-condition`: the commit may only have set up the condition). `revert_only_cause` therefore needs `workload_spec: true` and fails to load without it. Zoo: `ZOO_AI_CHALLENGE` other than `off` and the `ZOO_GEN1_FIXES` parts `config_refs` / `facts_only` are errors; `ZOO_GEN1_FIXES=on` still adds `workload_spec: true` and turns on `verify.discriminating` / `cure` and `gate.exclude_rollout_cures` (`resolved`). Replay gate on a corpus written at 3092237: 0 differences in all variants; kernel lines unchanged (3987).
- **Kernel size budget raised from 4000 to 5000 non-test lines (architecture v2 §11).** After the arbitration (A2) the kernel is about 13 lines under 4000; the safety rules as policy data (A3) are kernel duties too. The size check still only warns.
- **Diagnosis arbitration: `pipeline.arbitration: first | conservative` (architecture v2 step A2; default `first` = byte for byte as before).** Under `conservative` the stages after the first conclusion still run and their conclusions are compared with the first (`pipeline.Compare`: the place — `where` when both state one, else `category` — and the entity the cause is in — the diagnosis's target, else the symptom's; confidence is not read; a diagnosis without a conclusion is no opinion). Any conflict makes the diagnosis report-only (`<symptom>/conflict`: no conclusion, fix, mitigation or target; every stage's hypotheses, none accepted; the reason lists each stage's cause). On agreement the first conclusion stands unchanged; the highest confidence is recorded in the pipeline outcome and the trace only. A rules conclusion is final (`pipeline.Policy.Final`): it ends the chain under either mode. The model is never called only to arbitrate unless `arbitrate_model: true`. Trace: later stages' steps are `agrees` / `conflicts` / `skipped`, then a last `arbitration` step (`agreed` / `conflict` / `single`). Zoo: `ZOO_ARBITRATION=first|conservative` (unset = the platform default). Replay gate on a corpus written at 933d98c: 0 differences; the a11a79f / df7e2f2 corpora replay exactly as with 933d98c. New corpus variant `stages-conservative`; `conservative` vs `first` over every case and synthetic incident: only the synthetic conflict differs. Kernel 3987 lines (limit 4000).
- **Every diagnosis stage says why it abstained; zoo `ZOO_TRACE=on` (architecture v2, before A2; reason text only, conclusions and actions unchanged).** The model-free stages no longer abstain silently: `differential` (no trees / no facts: none of the N trees entered / why the trees left no single candidate: trees entered, candidates left, the trees' reasons), `peer_diff` (`peerdiff.AbstainReason`, from the provider's labels: no comparison / no unhealthy pod / no healthy peer / no separating difference / N suspects, none decisive / a decisive difference with no object, not declared healthy in the repository, or not a resyncable kind) and `dep_localization` (no localization / verdict tie, cycle, ... / suspect invalid or the target itself). A `diagnose.StageFunc` abstention passes its reason in the returned diagnosis's `Reason` (nothing else of it is read); none given = "abstained (no reason given)"; a crash or timeout of a model-free stage abstains with the fault as its reason (was silent). The "no conclusion" diagnosis lists every stage's reasons in the pipeline's order, each but the rules' prefixed by the stage's name (`...; differential: ...; peer_diff: ...`). Zoo: `ZOO_TRACE=on` renders `trace: {enabled: true, dir: <scenario>/traces}` so the offline trace is archived with the results (unset / `off` = byte for byte as before). Replay gate on a corpus written at e0110eb: 0 differences in 5 of 6 variants; `stages` 102 of 183 attempts differ only in `diagnoser engine verdict.reason`, `decision verdict.reason` and `decision outcome_note` (the stages' reasons appended). Kernel 3836 → 3842 lines.
- **fixes_2026_12_14.revert_only_cause: revert a repository commit only when that removes just the cause (default off; off = byte for byte as before).** On, a conclusion that would revert the commit (origin gitops_change, `revertable`) is report-only instead — no revert, no model-filled template fix — when (a) a change the partial revert would undo (`FaultRelated`) is outside the diagnosed place's fix surface (for a per-container place — startup_config, runtime_config, credentials, probe, image, code — a whole container added or removed counts as outside; pod-level places unchanged), or (b) the referenced-configuration check did not confirm the configuration the target reads is the commit's (`configNotFromRepo`: the commit only set up the condition). Changes the partial revert keeps do not count. When unsure it is report-only too: the commit's paths unknown (not recorded, or the list cut) or a path that does not say what changed (`…`, `(object)`). The origin is unchanged. Motivating case: a commit that added an unrelated `debug` sidecar together with the worker's env / envFrom change was reverted for a worker env fault. Zoo: `ZOO_GEN2_FIXES` part `revert_only_cause` (only when named). design §6.24.
- **Domain diagnosis is ON by default when a model is configured; two fixes before it (design §6.32).** No `domain:` section with an `ai` section = triage on, experts `network` + `lookalike` (built-in checklist `internal/server/domain_lookalike.yaml`, a test keeps it identical to `eval/discriminate/k8s-lookalike.yaml`) and `node` with `vocab: v0.3`, gate mode; `experts` / `triage` left out take these defaults. Off switch: `domain: {enabled: false}` (byte for byte the model diagnosis before domain diagnosis; needs no `ai` section). Zoo: `ZOO_DOMAIN` unset = the platform default, `off` = `domain: {enabled: false}`, `on` / `all` = explicit (now with `network`). Fix 1 — new `network` expert (`ai.NetworkExpertPrompt`): on connection errors between services, check the caller's configured host / port / protocol and the Service's port / targetPort / selector / protocol before blaming the path or a node; triage unchanged. Fix 2 — re-check: a conclusion whose chosen hypothesis holds but whose category is outside the vocabulary gets one turn to restate it (no revision used; one extra turn when it came on the last), and `toolreplay`'s grep reads by meaning (pattern in quotes, blank-space runs, "No … found" answers, JSON records); a false claim still fails. Replay gate: 0 differences on the a11a79f / df7e2f2 corpora (their only model-path incident triages to no domain); with every expert forced on, the gate reports the changed prompts on exactly the two model-path attempts. Kernel 3836 lines, unchanged.
- **Domain diagnosis: triage → domain experts, an option of the model stage (`domain:`, off by default; off = byte for byte as before).** New package `internal/domain`: a deterministic triage (no model call) turns what the platform already observed (event reasons, pod / node / component states, quotas, error texts, anomaly alerts; live: the context providers' facts on the symptom, `domain.FromSymptom`) into signals and names at most two domains (node, image, scheduling, admission, app, database, network); downstream signals count only without a local fault; no signal = the generic path. `ai.Expert` / `ai.DomainExperts` (`Diagnoser.Domain`): evidence documents + a prompt section + a vocabulary + optional look-alike checklists + an optional per-incident capability; only the triaged domains' experts apply, on a copy of the diagnoser; `Run.domain` records the triage and the experts. The look-alike checklists (`ai.Discrimination`, `eval/discriminate/k8s-lookalike.yaml`; gate = one send-back of an accepted conclusion of the group's family when its signals were seen, `Run.disc_gates`) and the node / control-plane prompt section come with it, reachable only through `domain:`. Server `domain: {triage, experts: [node, lookalike, code], checklist, mode}` (node needs `vocab: v0.3`; code is a no-op live), set on the main and the escalation diagnoser; zoo `ZOO_DOMAIN=on|all`; `remedy cobench-triage` (offline triage, no model). Not a pipeline stage of its own: the triage never concludes, it shapes the model's run; the kernel is unchanged. Checked: replay gate 0 differences off; triage and rendered expert prompts identical to the research branch on the 200 dev cases. design §6.32.
- **zoo queue: `zoo_queue_tasks{status="pending"}` no longer counts tasks of cancelled or disabled jobs.** Their still-pending tasks, which the engine never takes, are now counted as `cancelled` / `disabled` (cancel wins); `pending` / `running` / `done` / `incomplete` mean real work. Test: `TestMetricsTasksOfCancelledAndDisabledJobs`.
- **Kernel size budget raised from 3000 to 4000 non-test lines (architecture v2 §11).** Supervision, the stage pipeline and the restart limits are kernel duties by design; the size check still only warns.
- **Restart limits and the escalation ladder (Erlang/OTP restart intensity; architecture v2 §3 item 4, §5; design §6.31; default off, byte for byte as before).** `restart_limit.repeat` (kernel `decide.RepeatLimit`): the same action on the same object with a PR opened `limit` times within `window` across incidents is not proposed again — root fix → the diagnosis's mitigation (a different action) → report only for a human, the reason saying how often it was tried; per-action bounds in `actions`. `restart_limit.intensity` (kernel `supervise.Intensity`, `SetIntensity`, `AtLimit`, `Suspend`, new fault cause `suspended`): a supervised call that panicked / timed out `limit` times within `window` is not made for `backoff`; an incident whose steps did is handed to a human (`server.Server.guard` / `crashLooping`). Every escalation is traced (new event `escalation`, not compared) and counted (`remedy_escalations_total{kind,to}` on `/metrics`). Replay gate 0 differences.
- **Architecture v2 A5: the intake extension point's admission policy out of the kernel (design §6.30; behaviour unchanged).** New kernel package `internal/admission`: `Policy{Admit(ctx, Reader, Input) ([]Decision, error); Release(ctx, Reader, Input) ([]port.Incident, error)}`, a read-only `Reader` (`GetIncident`, `ListByState`; `port.Store` satisfies it, `port` unchanged), `Input{Todo, Scan, Now}`, `Decision{Incident, Action (Diagnose / Wait / Hold / Close), By, Changed, Outcome, Note}`; the incident states, `AnnotationHeldBy`, `SourceCorrelated` / `Correlated`, `FromCompleteScanner` moved there (aliased in `server`). The loop applies the decisions (every store write, the report, the outcome); the policy never writes. Root-first order, cascade hold, same-workload correlation and settling move to the new plugin package `internal/cascade` (the default when `server.Deps.Admission` is nil; config unchanged). `server/cascade.go` is now glue; `targetLocks`, `bindToRoot`, `workers`, `Report.merge` moved to the kernel file `server/locks.go`; `server/correlate.go` is gone. Kernel 3682 → 3513 lines. Replay gate 0 differences on both corpora.
- **Architecture v2 A1: one interface for the diagnosis stages, run by the kernel in a configured order (design §6.29; default behaviour unchanged).** New kernel package `internal/pipeline`: `Stage{Name; Run(ctx, Input) (Result, error)}` with `Result{Diagnosis (nil = abstain), Confidence, Reasons}`, an optional `Supervised` → `Policy` (supervision kind / name, detached, fault ends or abstains, fault reasons, error text, gated), `Run` (each stage under `supervise.Call`, first conclusion wins, abstain → next, a stage's own fault → abstain, error → abort; each step traced: new trace event `step`, not compared) and `Select` (by name; unknown / repeated = error). The rules, the AI fallback and each model-free stage are stages (`internal/diagnose/stages.go`: `rules`, `model`, `diagnose.FuncStage`). `diagnose.Engine.ModelFreeStages` / `.StageNames` are replaced by `.Stages` and `.Pipeline`; `diagnose.DefaultPipeline` = rules → model (when configured) → differential → peer_diff → dep_localization, which is today's behaviour (the model abstains only on a fault). New config `pipeline: {diagnose: [...]}` (unknown / unconfigured / repeated stage or an empty list = config error) lets model-free stages run before the model. New supervision kind `rules` (unbounded by default). Replay gate: 0 differences on the a11a79f and df7e2f2 corpora (234 attempts each).
- **Architecture v2: supervision of every per-incident plugin call (Erlang-style "let it crash + supervise", design §6.28; no-fault behaviour unchanged).** New kernel package `internal/supervise`: `Call` runs a plugin call in its own goroutine with a per-kind timeout, recovers a panic, abandons an overrun; a fault is logged with its stack (redacted value), written to the trace (new event `fault`, not compared by the replay) and counted (`/metrics` on `remedy serve`: `remedy_supervised_faults_total{kind,cause}`). `Recover` is the safety net around each incident's step and each pass. Wrapped: context providers (fault = that provider's error, its changes dropped), rule-engine source queries (= a query error, retried), model-free stages (= abstain, the next stage goes on), the AI fallback (= abstain, back to the model-free stages, else "no conclusion" naming it) and its revision, the accuracy gate (= gate error, report only), the verifier's health check and regression watch, scanners; propose / PR poll / verify / closing per incident and the pass behind `Recover`. Timeouts in `supervise.timeouts` (default: stage 1m, verify 5m, scan 5m, the rest unbounded beyond the plugins' own timeouts and `pass_max`). New kernel API: `diagnose.Engine.StageNames` / `.Timeouts`, `verify.Verifier.Timeouts`, `server.Options.Timeouts`. Replay gate: 0 differences on the a11a79f corpus (234 attempts). Kernel 3146 → 3510 lines (helper package 184). Also: a stale comment in `internal/contract` (`decide.LegacyNameFor` → `axisrules.LegacyNameFor`).
- **Architecture v2: slim kernel, move only (no behaviour change, every switch kept).** The kernel is defined in one place (`internal/arch/kernel.go`) and checked by `go test ./internal/arch`: its size (non-test lines; warns over 3000, does not fail yet) and its imports (no plugin package beyond the listed debt; `internal/decide` never imports `internal/ai`). Measured 5012 → 3146 lines. Moved out: the axis rules, platform facts, `fixes_2026_12_14` and the 1.1 category names from `internal/decide` into the new `internal/axisrules`; the workload health check and the regression watch from `internal/verify` into the new `internal/verifycheck`; AI escalation and cascade configuration and the drift reconciliation call out of the loop's files. New kernel API: `decide.AllowPolicy.Apply`, `verify.HealthChecker`, `verify.RegressionWatcher` (`Verifier.Health` / `Verifier.Regression` take them; `Regression` was a bool). Replay gate: `TestReplayCorpus` writes a corpus of 234 attempts (cases × rules PR / report-only / switches / model-free stages, AI with a scripted model), `scripts/replay-gate.sh` replays it with each step's binary; 0 differences after every move.
- **Incident trace and offline replay (`trace`, off by default; off = byte for byte as before). Architecture v2 step A0: the safety net for every later refactoring step.** New package `internal/trace`. With `trace: {enabled: true, dir: …}` (default `<state>/traces`) every handling of an incident is written to an append-only `<incident>.jsonl` (`remedy-trace/v1`, one event per line, one attempt per handling, written in one append): the incident as handed to diagnosis and the moment (`begin`), what each context provider changed in the symptom (`context`), every source query of rules and AI and its result (`query`), every model call (`model`: model id, a hash of the prompt with the per-run nonce normalized — never the prompt — and the reply), every accuracy-gate question and answer (`gate`), each model-free stage's verdict or abstention (`stage`: differential, peer_diff, dep_localization), the AI fallback's and the engine's output (`diagnoser`), the loop's decision after its own checks (`decision`: state, conclusion, fix, mitigation, reason, outcome) and, in PR mode, the proposer's input and output (`propose`, recorded only). Every string goes through the regression fixtures' redaction plus its JSON forms before it is written; events where something was hidden say `redacted: true`. `remedy replay --trace FILE|DIR [--config remedy.yaml] [-v]` rebuilds the same diagnosis pipeline from the configuration with no cluster, no Prometheus and no model (VCR-style: recorded answers, "not recorded" is an error, a changed prompt is a miss), runs the loop's own diagnose step over each recorded incident, prints per-incident differences of every stage / diagnoser output and the decision plus a summary, and exits 1 on any difference. Central edits: `Deps.Trace` and two lines in `Server.diagnose`; in `Build` one wrapping call each for context providers, gate, diagnoser and proposer (each returns its argument when off); `Config.Trace` and its check. Tests: `TestTraceReplayRules` (PR mode, and a changed rule category is a difference), `TestTraceReplayReportOnly`, `TestTraceReplayModelFreeStages` (all three stages conclude; peer diff off is a difference), `TestTraceReplayBuildAI` (the serve wiring with a scripted model and the gate, Prometheus gone before the replay; a changed max_turns is a prompt miss), `TestTraceOffWrapsNothing`, `TestTraceRedactsSecrets`, `TestNilTracerWrapsNothing`, `TestSourceWrapperKeepsHelp`, `TestPromptHash`. design §6.27.
- **peer diff: unhealthy pods vs their healthy peers (`peer_diff`, off by default; off = byte for byte as before).** New package `internal/context/peerdiff`, one context provider plus one deterministic stage. The provider (read-only `kubectl get` of pods / replicasets / configmaps, Secrets and events optional, nodes only for a node suspect; at most 100 pods, 3 sibling namespaces) compares the target's unhealthy pods with healthy peers: replicas of the same workload, or the same workload in `peer_diff.namespaces` when the namespace has none. It compares the effective pod spec (env values, including values resolved from ConfigMaps / Secrets by the pod's start time against the object's last write, by hash only and never printed), volumes and mounts, image and digest, resources, probes, scheduling, service account, node, and template revision. Pod name and start time do not count. Differences are ranked by how cleanly they separate unhealthy from healthy pods. Output: labels `remedy_peer_*` and the document `peer_diff` (only when there are suspects). The stage (one of `diagnose.Engine.ModelFreeStages`, before deploc: only when no rule matched and no model is configured) concludes on one decisive difference. If the repository declares the healthy side of a workload / ConfigMap / Secret: `config_drift`, `gitops/resync` of that object (rule id `peer-diff`). If the unhealthy pods are all on one node, nothing else differs, and something corroborates it: a node suspect, L0, report-only. Anything else is evidence only. The resync takes the drift rule's path: the allow-list over the finished diagnosis and stray-over-drift apply. Zoo: `ZOO_NOAI_FIXES=peerdiff` (only by name; the knob is now a registry, one `noaiknobs_<part>.go` per part). design §6.26.
- **Dependency localization for the model-free path (`dep_localization`, off by default; off = byte for byte as before).** A gen2 loss: the culprit is an upstream workload with no incident of its own, only the caller's SLO alerts fire, and the diagnosis names the alerting workload (or nothing). New package `internal/deploc`: (1) a context provider builds the target's dependency graph from the repository (`upstream.BuildGraph`, #163's discovery extended to every edge, fan-in, cycles and external Services; bounded by `max_depth` 4 / `max_nodes` 12), reads each node's health with one read-only `kubectl get` (missing, scaled to zero, not ready, unschedulable / pending pods, crash loop, image pull, container config errors, restarts since 5 min before the symptom, Services without ready endpoints) and, with `source`, the kubelet's probe failures and firing alerts, and localizes by consistency: the deepest unhealthy node none of whose dependencies is unhealthy — decisive only when it is unique, not the target, and everything below it is visible and expanded; ties, cycles, unobserved external dependencies and graph bounds abstain. Labels `remedy_deploc*`, document `dependencies`; for a suspect also its own repository commit and rollout (`upstream.WorkloadChange`). (2) A stage the rule engine consults only when no rule matched and no model is configured (`diagnose.Engine.ModelFreeStages`, an ordered list: the first stage that concludes wins): a report-only diagnosis (`rule: dep-localization`) whose `diagnosis.target` is the upstream workload and whose cause names the alerting incident as its symptom; place from the suspect's signals (scheduling / image / startup_config, else dependency; `where: caller` = always dependency), origin `gitops_change` only when the suspect's commit and rollout back it and its fields fit the place; `culprit_object` with vocabulary v0.2+. Never a fix or mitigation on the alerting workload. Gap recorded, contract unchanged: reverting the upstream commit needs a workload field on `revert-change` (it acts only on the proposal's target, which is the symptom's workload for that op), so the reason says a human reverts it. Zoo: `ZOO_NOAI_FIXES=deploc` (or `on`). Design §6.25.
- **zoo queue: metrics a watcher outside the controller needs to replay the auto reset decision and tell an idle cluster's troubles apart (new metrics; `probe_details` off by default).** `zoo_queue_cluster_unhealthy_probes` is zeroed by the very probe that starts an auto reset, so a scrape never saw the count the decision was taken on: `zoo_queue_cluster_unhealthy_run_probes` is the same run, not zeroed by the reset (it ends with the next healthy or not-idle probe), `zoo_queue_cluster_unhealthy_run_last_probes` keeps the length of the last run that ended until another one ends (probes can come seconds apart under `fast_poll_seconds`: on 2026-12-13 a 30 s scrape saw one unhealthy probe, then the auto reset), and `zoo_queue_cluster_auto_reset_timestamp_seconds` says when the controller last reset the cluster by itself. `zoo_queue_invalid_reasons{class}` counts the invalid-attempt reasons kept in the state per cluster by class (`integrity`, `unclean`, `inject`, `no_result`, `other`; never the text), so "integrity not clean" is visible before a whole batch is lost. `probe_details: true` makes the idle probe also report whether the cluster API answers on its machine (`zoo_queue_cluster_api_ok`: a dead port forward makes a cluster unhealthy while the machine answers), the scenario cleanup leases still pending (`zoo_queue_cluster_cleanup_leases`) and the finished pods still in the cluster (`zoo_queue_cluster_finished_pods`); two read-only kubectl calls per idle probe; no decision of the controller reads them. Tests: `TestMetricsUnhealthyRunSurvivesTheAutoReset`, `TestProbeDetailsOffByDefault`, `TestMetricsProbeDetails`, `TestProbeScriptDetails`, `TestMetricsInvalidReasonsByClass`.
- **fixes_2026_12_14: three more switches against detection gaps — outside the namespace, upstream changes, the resync's own cause check (all off by default; off = byte for byte as before).** (1) `fixes_2026_12_14.stray_cluster` (needs `kube_state`): workloads of other namespaces that nobody declared, made shortly before, are listed when a pod of the namespace cannot be scheduled for capacity (their pods fill the nodes), and cluster-level admission objects (ValidatingAdmissionPolicy / binding, webhook configurations) written shortly before whose namespace selector takes in the namespace; read-only `kubectl get -A`, each part may fail alone, at most 5 each; labels `remedy_k8s_foreign*` / `remedy_k8s_admission*`. (2) `fixes_2026_12_14.upstream_facts` (needs `recent_change` + `workload_spec`): the workloads the target depends on (Services its configuration names as hosts, in the rendered repository; Secret values read in memory for host names only, never output), up to 2 hops / 3 workloads, get the target's recent-change record (repository commit + rollout) appended to the recent-change document and labels `remedy_change_upstream*`; decide keeps a model's gitops_change backed only by such an upstream commit (paths must fit the place) but never reverts the target for it. (3) `fixes_2026_12_14.resync_cause` (needs `kube_state` + `workload_spec`): a resolved resync whose object no longer differs from the repository records `cause` in `verified` (and `cure: cause_removed` with `verify.cure`); still differing, or not comparable, records nothing and says so. Zoo: `ZOO_GEN2_FIXES` parts `stray_cluster`, `upstream_facts`, `resync_cause` (only when named; `on` keeps its four parts).
- **fixes_2026_12_14: four platform mechanisms that turned correct conclusions into wrong actions, each behind a switch (default off, byte for byte as before).** `fixes_2026_12_14.origin`: a rollout is also read from the pod template (a new ReplicaSet / StatefulSet update revision) when no container started, so a commit whose new pods never start (gated, unschedulable, refused) is still followed by a rollout (`remedy_change=rollout`); the scheduling place's fix surface lists every pod spec field the scheduler reads (scheduling gates, node name, priority / preemption, runtime class and overhead, resource claims …); the referenced-configuration check (`recent_change.config_refs`) overrides the origin only for a place a workload commit can explain. `fixes_2026_12_14.stray_over_drift`: an active undeclared object that existed before a drift and names the drifted object in what it runs (`remedy_k8s_stray_drives`) wins over the drift: the rule engine reports the stray object instead of resyncing, no platform resync, no resync from the drift reconciliation. `fixes_2026_12_14.drift_memory`: a drift the kube_state context saw shortly before, on an object restored after the symptom started (`remedy_k8s_drift_restored`), still backs an out_of_band origin. `recent_change.baseline_markers`: commits with an operator-named marker line (`{namespace}` = the target's namespace) are a baseline: they and earlier commits are not recent repository changes, and the recent-change lookback stops there. Zoo runner `ZOO_GEN2_FIXES=on|origin,stray_over_drift,drift_memory,baseline` (the runner commits the marker at the end of every reset). design §6.24.
- **zoo runner: scenario cleanup no longer leaves residue that later resets cannot remove.** In a 480-run batch 30 runs ended invalid: (1) a `delete` step's name and namespace were not rendered, so a name with `@NS@` matched nothing and `--ignore-not-found` reported success; helper pods named after the lane stayed, and the next run of the same scenario on that lane failed to inject with `AlreadyExists`; (2) a scenario that loads the API server ran its cleanup while the API server was unreachable, every step failed once and nothing tried again; the namespace it had made stayed, and every later reset of every lane on that cluster failed the integrity check until a rebuild. Now delete steps are rendered (and cluster-scoped kinds are deleted without `-n`); cleanup steps are retried on transport errors (5/15/30/60 s); and before a fault goes in the runner writes a cleanup lease (`$W/pending-cleanup/<lane>.json`, the scenario's declared deletes rendered for its lane), removed when the cleanup finished without an error. A lease still there at a reset (failed cleanup, cancelled batch, crash) is that lane's residue by construction: the reset runs its deletes first and waits for the objects to go (`clean.json` `residue`); a lane with a scenario running in this process is never touched; a lease is given up after 5 failed resets (integrity still reports what is left). A reset is not skipped while a lease is pending.
- **`remedy learn --verified-only`: draft rules only from fixes that verifiably removed the cause (off by default).** A human "correct" label says the diagnosis was right, not that the fix removed the cause: a resolution on the alert alone can be a wrong fix that silenced a secondary alert, and one resting on the fix having replaced the pods (`cure: rollout`) may have taken the fault away with the old pods. With the flag, a case counts only if its outcome is resolved, its cause check held (`verified` has `cause`) and its cure is not `rollout`; the skipped ones are counted in the note ("另有 N 个…不算"). `learn.Config.VerifiedOnly`, `learn.CandidatesOf`; `Candidates` is unchanged. Test: `TestCandidatesVerifiedOnly`.
- **zoo runner: `ZOO_GEN1_FIXES` can name one fix at a time.** Besides `on` / `off` it takes a comma list of `config_refs` (`workload_spec` + `recent_change.config_refs`), `facts_only` (`recent_change.facts_only`) and `resolved` (`verify.discriminating` / `cure`, `gate.exclude_rollout_cures`), so an examination can compare each fix alone; an unknown part is an error, `on` is all three as before. Test: `TestGen1FixesParts`.
- **Where vocabulary v0.3 behind `vocab: v0.3`: v0.2 plus the place `node_component` (off and v0.2 byte for byte as before).** `node_component`: a Kubernetes system component workloads depend on is down or misbehaving — on a node the kubelet, container runtime, kube-proxy or CNI agent; on the control plane the scheduler, controller manager or another; seen from the workloads as pods Pending with no scheduling events, pods not started, services not reachable, or a node NotReady. It is appended after `admission` to the prompt's where list (`decide.Vocab.Wheres` / `ValidWhere` / `ResolveFullIn`), and the prompt says how it differs from `scheduling` (the scheduler works and names taints / selectors / capacity / quota), `network` (NetworkPolicy, Service selector / ports), `dependency` (a downstream fails while nodes are healthy) and `startup_config` (the container fails on its own configuration on a healthy node); its `culprit_object` is `Node/-/<node>` or the component's own pod / static pod. Like `admission` it is cluster-level: Decide reports it (`humanWheres`, `Expected` report-only, no automatic fix) and an `out_of_band` origin needs no drift finding (`driftBlind`). `contracts/diagnosis.schema.json` lists it in the `where` enum; `action_policy.allow` rules may name it (checked against the newest vocabulary); `remedy taxonomy expect -vocab v0.3`; zoo runner `ZOO_VOCAB=v0.3`. The drift table does not produce it (drift compares workload fields), so the scorer's `-drift-table v2` is unchanged; key rows can name `node_component` as W directly. With `vocab` unset or `v0.2` the prompt is byte for byte as before (checked against main) and `node_component` from a model is dropped for the category's where. Tests: `TestVocabV03NodeComponent`, `TestPromptVocabV03`, `TestVocabV03Conclusion`, `TestTaxonomyExpectVocabV03`, `TestVocabOffUnchanged` / `TestWhereOfDriftIn` / `TestVocabConfig` / `TestAllowOpsConfig` / `TestGen1KnobsOnLoad` / `TestGen1KnobsRefuse` extended; `TestSchemaAxisEnums` compares the schema with the v0.3 places.
- **Where vocabulary v0.2 behind `vocab: v0.2`, zoo switches for the next examination, and allow-lists that name one op (all off by default; off = byte for byte as before).** (1) `vocab: v0.2` (taxonomy contract v0.2): the place `admission` (an admission webhook / ValidatingAdmissionPolicy / pod-security standard rejects creating or updating an object) is appended to the prompt's where list and accepted by `decide.Vocab.ValidWhere` / `ResolveFullIn`; it is a cluster-level object, so Decide reports it (`humanWheres`), `Expected` says report-only, and an `out_of_band` origin needs no drift finding (`driftBlind`). The conclusion gets the optional field `culprit_object` (`<Kind>/<namespace>/<name>`, `-` as the namespace of a cluster-level object; new optional field of diagnosis/v1 in `internal/contract` and `contracts/diagnosis.schema.json`, whose `where` enum also lists `admission`): asked for in the prompt, parsed (a malformed value is left empty and recorded as a repair), stored with the diagnosis and copied into the zoo's `results.json`. The prompt says constraint objects (NetworkPolicy, ResourceQuota, LimitRange, admission policies) are never `stray_object` and how admission differs from quota (`scheduling`) and node-side start failures (`startup_config`). The drift diffs' place comes from one table (`decide.WhereOfDriftV2`: the platform's structured reading plus the fields it lacked — args / command, envFrom, volumes — then the scorer's keywords); the scorer reads it with `-drift-table v2` (recorded as `drift_table: taxonomy-v2`), the frozen yardstick-v1 table stays the default. `remedy taxonomy expect -vocab v0.2` accepts W `admission`. With the switch off the prompt is the golden prompt, `decide.Wheres` and the default-tier snapshot are unchanged, and a model's `admission` / `culprit_object` is ignored as before. (2) zoo runner: `ZOO_VOCAB=v0.2` adds `vocab: v0.2`; `ZOO_GEN1_FIXES=on` turns on every switch of #155 / #156 (`workload_spec`, `recent_change.config_refs` / `facts_only`, `verify.discriminating` / `cure`, `gate.exclude_rollout_cures`); `ZOO_ACTION_ALLOW=<file>` puts that YAML file in as `action_policy.allow` after the platform's check; unset, the rendered config is unchanged. (3) `action_policy.allow` actions may name one op, `<plugin>/<op>` (checked against the fixer plugins' ops): `default: [revert, gitops/resync]` allows the revert of the commit and the single-object resync and nothing else; `revert` / `fix` keep their meaning. New `mitigations:` (omitted = not checked, as before; `[]` = none). With an allow-list the server now applies it once more to the finished diagnosis (`decide.AllowPolicy.Final`), so a rule's own fix, the drift reconciliation's resync and a mitigation go through it too (before, a rule's own fix was never checked). Tests: `TestVocabOffUnchanged`, `TestVocabV02Admission`, `TestWhereOfDriftIn`, `TestAllowOps`, `TestAllowFinal`, `TestPromptVocab`, `TestCulpritObjectForm`, `TestVocabConclusion`, `TestRuleConclusionAxesVocab`, `TestVocabConfig`, `TestAllowOpsConfig`, `TestAllowFinalServer`, `TestGen1KnobsOffChangesNothing`, `TestGen1KnobsOnLoad`, `TestGen1KnobsRefuse`, `TestDriftTableSwitch`, `TestTaxonomyExpectVocab`; `TestSchemaAxisEnums` now compares the schema with the v0.2 places.
- **zoo queue: a probe cut off by the controller's own shutdown is no longer "unreachable".** Every restart logged all remote clusters unreachable for a moment (context canceled) and showed it on the dashboard; the probe now keeps the last state, with no retry, log line or metric change.
- **Three switches for what "resolved" rests on (all off by default; off = as before).** In the same 23 runs every "resolved" rested on the triggering alert alone: the verify default a `runtime_config_value` proposal borrowed from `crash_loop_bad_config` (`restarts == 0`) was already true at detection, and the alert cleared because the revert's rollout replaced the stale pod, whatever the cause was. (1) `verify.discriminating`: at resolution the verify query is also evaluated at detection (the diagnosis's evaluation time, else the symptom start; only a time before the fix went live); if it held then, `symptom` is left out of the outcome's `verified` and the note says why. A `runtime_config` proposal whose default would be borrowed from another category gets the triggering alert's recovery (`verify.TriggerQuery == 0`, with the borrowed default's source / within / hold) instead; a default configured for the category itself still wins; a symptom that is not alert-born keeps the borrowed one. No scenario name is involved. (2) `verify.cure`: a resolution records `cure` in the outcome (new optional field of outcome/v1, `contracts/outcome.schema.json`): `cause_removed` when a cause check held, `rollout` when the target's pods started after the fix went live (`count(kube_pod_start_time{…} >= live−1m)`; a gitops fix of a workload when that cannot be asked) and nothing checked the cause, else nothing. (3) `gate.exclude_rollout_cures`: in the accuracy gate a resolved PR with `cure: rollout` and no cause check is a sample but not accurate (`gate.AccurateStrict`). Tests: `TestDiscriminatingAndCureOffUnchanged`, `TestDiscriminating`, `TestCure`, `TestDefaultVerifyDiscriminating`, `TestAccurateStrict`, `TestGateExcludeRolloutCures`, `TestResolvedSwitchesConfig`.
- **Four switches against a revert opened only because a commit came first (all off by default; off = byte for byte as before).** An investigation of 23 PRs on two worker scenarios found the platform reverting a harmless commit: the repository finding ("a commit changed the target and a rollout followed it") forced the origin to `gitops_change` whatever else had changed, the material for the model said so as a conclusion, `decide.Decide` read no confidence and no allow-list, and the zoo runner merged every PR within a second. (1) `recent_change.config_refs` (needs `workload_spec`): the workload spec provider writes the ConfigMaps / Secrets the rendered pod template references (env `valueFrom`, `envFrom`, volumes, projected sources; `:repo` marks one the repository declares), and on a repository finding the recent-change provider checks each in kube-state-metrics metadata (creation time, resource-version writes; never a value) between the commit (a sync window later for a declared one) and the symptom. One written or created after the commit, or one it cannot confirm, makes the origin `unknown` instead of `gitops_change` (no revert), with the reason in the diagnosis and the facts in the text for the model. (2) `action_policy.allow`: an operator-written allow-list Decide reads after its axis rules: per category / where the actions allowed (`revert`, `fix`; `[]` = report only), a `default`, `min_confidence` (AI conclusions only) and `needs_human` (a fix with fields a human must fill); what it does not allow is report-only with the reason. Never read from a scenario or an answer key. (3) `recent_change.facts_only`: the repository finding in the model's material states the commit, its rollout and how many template changes followed, never "the platform takes the origin as gitops_change". (4) zoo runner `ZOO_NO_MERGE=on`: the runner no longer merges and applies a PR (it keeps the body and diff), an open PR ends the incident's part of the run, and `results.json` records `pr_opened` and `merged` apart; `ZOO_MARK_GATE_BYPASS=on` marks a run whose remedy log shows a gate bypassed by `gate.lab_bypass` (`gate_bypassed`, a note, the summary's PR cell): under a production configuration that step stops at a report. Record only. Tests: `TestResolveConfigRefs`, `TestDecideAllowOff`, `TestDecideAllow`, `TestApplyAxesAllowAndConfigRefs`, `TestEnrichConfigRefsSwitch` (both providers), `TestGitopsFactsOnly`, `TestNoMergeOffUnchanged`, `TestNoMergeOn`, `TestGateBypassMark`, `TestGen1DefectSwitchesConfig`; the default-tier snapshot of Decide / Resolve is unchanged.
- **zoo queue: a batch archive that could not be copied back is tried again until it is.** An ssh failure at the end of a batch (exit 255) used to leave its results on the machine with the task done and only a log line; seven batches were found missing when an experiment was scored. The failed archive is now kept in the state (`unfetched`) and tried again from the next tick: one minute later, then doubling up to every 30 minutes, without end. `status` lists what is not copied back yet (`!! N batch result(s) not copied back yet … do not score these jobs before they are`), the metric `zoo_queue_results_unfetched` counts them, and the log says when one is fetched.
- **zoo queue: a probe that fails fast is tried once more, and "unreachable" is logged with its reason.** A cluster showed "unreachable" for 90 s with ssh up: two probes failed in under a second each, and the reason was only in the state, overwritten by the next probe. A probe that fails within 10 s is now tried again after 5 s (a slow failure, a machine that is off, is not: it would double every probe round); only two failures make the cluster unreachable, logged as `<machine>/<cluster> unreachable (failed twice): <reason>`, with `reachable again` when it answers.
- **zoo reset: an absent SLI metric also pokes Prometheus.** A Probe made just before the reset left `SLOMetricAbsent slo=web-probe` waiting 3 min 21 s on a rebuilt cluster (the Probe's config had not reached the Prometheus pod yet); the 20 s poke now also runs while an `SLOMetricAbsent` alert is pending or firing. Same cluster rebuilt again: 118 s in all, quiet in 21 s (5 min 35 s).
- **zoo reset: a quiet wait counts only when Prometheus sees the lane, and it makes Prometheus look sooner.** On a cluster just built, a lane passed its quiet wait 70 s before Prometheus first scraped it: "no alert" then meant "nothing looked" (the new PodMonitor and rules reach the Prometheus pod as mounted files the kubelet refreshes only at its next sync, 104 s after the PodMonitor was made). A clean poll now also needs one scraped target of the lane's namespace and one loaded alert rule labelled with it (`observed.go`); while that is not so the wait says `not observed: …` and touches the Prometheus pod's annotations every 20 s, which makes the kubelet sync it at once. Measured on a rebuilt cluster: the lane observed 21 s into the wait (the second lane of the previous rebuild waited 81 s), rebuild and reset 125 s (176 s).
- **zoo: the reset after `zoo.sh rebuild` skips what a new cluster does not need, and `-reset` resets the lanes at the same time.** `ZOO_RESET_FRESH=1` (set by `zoo.sh rebuild`, replaces `ZOO_RESET_FRESH_DB`): no database rebuild, no first sweep, no session cleanup, no workload restart, no stale-pod pass, no wait after "chaos" (the pods are new); the apply, the sweep of undeclared objects, the pod fix, the quiet wait, the gate and the integrity check stay. `zoo-runner -reset` (what `zoo.sh start` runs) resets every lane at the same time instead of one after the other (37 s + 37 s before); the integrity baseline is now written and read under a lock, since two lanes may find it missing at once. Measured, rebuild and reset together: 96 s on one machine (343-382 s before #148's fresh database), 116 s on another (136 s).
- **zoo queue: `reset: rebuild` (a reset that drops what nobody knows of), and `zoo.sh` imports one at a time and checks its pull cache.** A reset can only undo what it knows of: a load generator a cancelled batch left in `zoo-load` kept two clusters unhealthy through every reset (one for 25 minutes, two failed quiet gates), 2026-12-13. `reset: rebuild` in the queue config makes every reset of the queue (cancel, `auto_reset`, `zoo-queue reset`) run `zoo.sh rebuild` instead of `zoo.sh start`; the default stays `start`. `zoo.sh rebuild` with no lane named now rebuilds the lanes the cluster had (the gitops overlays besides `zoo`) and then resets to the baseline the way `start` does, all under one zoo lock; that reset leaves the new database alone (`ZOO_RESET_FRESH_DB=1`): rebuilding it while the load generator places orders failed a few, and on a cluster a minute old the 5m window holds too few good orders to dilute them, so the order-intake burn alert held the quiet wait for 3 minutes (200 s; 20 s without the database rebuild: one rebuild with its reset 343-382 s before, 136 s after). Measured with the pull cache, 13 clusters on four machines rebuilt at the same time: ready for a scenario after 67-297 s (reset median 254-343 s, slowest 702 s). Two fixes found on the way: (1) `k3d image import` of four clusters of one machine at once lost two imports ("short read"); the import now waits for the others of the machine (`$ZOO_CACHE_DIR/import.lock`, lockf or flock) and is tried up to three times. (2) Three machines ran the cache containers but lacked `registries.yaml`, so every new cluster there pulled ~600 MB from the internet (411 s and a timed-out postgres pull, 67 s with the file); `up` now writes the file when the containers run without it, says so when there is no cache at all, and uses the cache only when its containers run.
- **zoo queue: optional Prometheus metrics (`metrics: host:port`, off by default).** The controller serves `GET /metrics` (text format, standard library only) with what it sees: per cluster a state set (`free`, `quiet`, `running`, `stale`, `busy`, `hold`, `blocked`, `unhealthy`, `guard`, `unreachable`, `resetting`, `unknown`), whether it is free, consecutive unhealthy probes, the last probe / last answered probe time and the time the probe round spent on it; per machine the free memory and load the probe reported; the duration of every tick (histogram, plus the last one and the age of the tick in progress); resets by cluster, trigger (`auto`, `cancel`, `manual`) and result, with their duration; ended batches by exit code; the last successful read of every running task's batch and whether it is stale; tasks by status; valid / invalid / remaining scenarios per job. The end of a reset was not recorded before: it is now the first probe (at least 30 s after the start) that finds no zoo runner and no zoo lock on the cluster, a success when that probe finds it healthy; `zoo-queue reset` leaves a note in `state/resets/` so the controller follows hand-started resets too. Reset and batch counters are kept in `state.json` (`counts`) and survive a restart. Labels are only machine labels, cluster names, job / task ids and fixed words; no ssh target, path, key or probe text (tested). Tests: `metrics_test.go`.
- **zoo queue: `status` says when a running task's numbers are old.** A running task shows the progress the controller last read (`10/12 ok`); when the machine cannot be reached (a hung WSL, a dropped VPN) that number stays as it was, and it looked current: a status said `10/12` for half an hour while the batches had already finished. The task now records when its batch was last read (`polled`); after three poll intervals (at least three minutes) without a successful read its row says `running?` and `STALE: last read HH:MM (N min ago) ... progress unknown`, and a line below the table counts them. State files written by an older controller have no `polled` and are not marked. Test: `TestStatusMarksStaleRunningTask`.
- **zoo integrity: the CoreDNS node list is no longer part of the fingerprint.** k3s rewrites the `NodeHosts` key of `kube-system/coredns` (and its own `objectset.rio.cattle.io/applied` record) whenever a node container restarts, so after a restart of a machine's containers the baseline of every cluster on it was stale and every batch was judged "unclean" at its first reset (a whole batch invalid, nothing run). The Corefile is still fingerprinted; only that ConfigMap is exempt. Test: `TestFingerprintCoreDNSIgnoresNodeHosts`.
- **zoo queue: pre-flight for a batch that cannot start, and two causes fixed.** (1) A `kubectl port-forward` started under the zoo lock inherits it; when its runner or `zoo.sh` was killed first, the forward lived on and held the lock for good (one cluster could not start a batch for 4 hours: lock timeout after 10 minutes, every scenario invalid). The forwards of `zoo.sh` and the runner now close fds 3-9, and the probe reports `stray=` (a port-forward holding the lock while nothing runs). (2) A PrometheusRule created from a dump of another object keeps a `resourceVersion` in its last-applied annotation, and every later `kubectl apply` of it fails (`resourceVersion: Invalid value: 0`, batch rc=9). The probe reports `bad_rules=`; the queue heals an idle cluster at once (`heal_cluster`: stop the stray holder, delete the bad rule, drop the integrity baseline that held its old annotation), a reset heals first (a stray holder would block the reset itself), and `batch.sh` heals and retries once when the rule sync fails. A cluster with either finding is not handed a batch.
- **zoo reset: alerts that compare the present with the previous hour (`RemedyServiceTrafficDrop`, `RemedyNamespaceTrafficDrop`, `RemedyConsumerThroughputDrop`) that became active before the reset are not counted by the quiet wait and the clean gate.** After the reset removed a load (25 orders a second for 8 hours into lane zoob) the present is "a drop" against the median of the hour before for about half an hour: nothing is wrong, but the quiet wait gave up after 12 minutes twice and three clusters (six lanes) were out of work for that long. The activation time comes from `ALERTS_FOR_STATE`; one that became active after the reset, or whose activation time is unknown, still counts. The queue's `health_cmd` (private config) leaves the same names out.
- **zoo reset: every deployment in the load namespace that is not the baseline's is deleted (not only `spike`); a skipped reset is refused when one is there.** `order-burst-single-worker` puts 25 orders a second into lane zoob and deletes the load in its own cleanup; a cancelled batch never gets there, and the reset removed one load by name only. The worker takes about 10 orders a second, so the backlog grew without end (77,000 orders on one cluster), `order-freshness` burned for hours and three of eleven clusters (the two on the Mac and one Windows lane) sat unhealthy; the auto reset ran once on each and did not help, because the reset did not touch the load. Baseline of the namespace: `users`, `users-*` (one per lane), `blackbox-exporter`.
- **zoo: cluster integrity (`ZOO_INTEGRITY=on`, `-integrity-baseline`, `-integrity-check`).** The clean gate and stamp only look at one lane's namespace; an agent with the tools a person has can also change the monitoring stack and its alert rules, Chaos Mesh, the other lane, cluster-scoped objects (RBAC, CRDs, admission webhooks, storage classes) and the nodes (taints, labels), and a lane reset does not undo those. The inventory fingerprints ~330 objects (kind/namespace/name -> hash of the normalized content: no status, no server-set fields, no node annotations, never Secrets, pods or events; lane namespaces are left to their own gate) and keeps a baseline next to the clean stamps; the check lists what was added, removed or changed. With `ZOO_INTEGRITY=on` the reset's gate also requires it (no baseline yet: the cluster as it is becomes the baseline, loudly). Measured on an idle cluster: 0 differences 60 s after the baseline (nothing flaps), five damages (a node taint, a ConfigMap in kube-system, a deleted alert rule, a ClusterRole, coredns scaled to 0) all found, 4-6 s per check. Not covered yet: node-level state (firewall rules, cgroup limits, kernel parameters).
- **repo: three build outputs that had been committed by mistake are removed** (`runner`, `e2e/zoo/runner/runner`, `e2e/zoo/queue/queue`, about 49 MB of executables, nothing referenced them) and ignored.
- **zoo queue: an unhealthy cluster says why (`health_why`), and an idle one that stays unhealthy is reset by the queue (`auto_reset`).** `health_cmd` only said "failed"; four of eleven clusters sat idle for hours (2026-12-12) because a worker that never reconnected after a start with the database unreachable left a 250,000-order backlog (order-freshness alert for ever) and a NetworkPolicy left by an aborted fault kept web from reaching api (degraded pages). `health_why` runs on the machine when `health_cmd` failed; its output, squeezed to one line (firing alerts, the zoo's NetworkPolicies with their age), becomes the reason in `status`. `auto_reset: {unhealthy_probes, min_interval_minutes}` (off by default): a cluster with no runner, lock, external driver or hold file that is unhealthy in that many probes in a row gets the queue's own reset (`zoo.sh start`, the one a cancel triggers), at most once per `min_interval_minutes` (default 120) per cluster, so a cluster that is still unhealthy afterwards is left for a human instead of being reset in a loop.
- **zoo: frozen evidence for replays, Gate 1 (`ZOO_SNAPSHOT=on`, fake `kubectl` / `psql`, manifest, trace).** Frozen just before the first diagnosis (not at the first alert): every kind the `kube` source can be asked for (cluster-wide, ~30 kinds incl. admission and chaos custom resources, never Secrets), the container logs (pod UID, container id, restarts, truncation) and the fixed database queries (tied to their definition hash), about 2 s on the zoo. `manifest.json` records per item its collection time and a status (`ok` / `empty` / `absent-kind` / `error` / `timeout` / `denied` / `not-run`, the original error text kept), the three times, the rendered config hash, the visibility (which sources were on, with which flags) and a content-addressed `snapshot_id`; a replay verifies every hash and refuses a snapshot that does not match, and applies exactly the live visibility (a source or flag the live run did not have is not given). Fake commands reproduce the status semantics: original errors verbatim, `ReplayError` for what was not collected or a damaged file (never disguised as a cluster error), `ReplayUnsupportedOperation` for anything else (`describe`, `exec`, `-o yaml`, free SQL ...), never an empty or invented answer. `-make-fixtures` also writes the observed tool trace (what the live diagnosis actually asked and was shown) beside the fixture. Replay results record `snapshot_id` and the evidence mode `SNAPSHOT_REPLAY_FIXED`.
- **zoo queue: a task starts from the cluster's own settings (`batch.sh` clean_env); the observation-level switch is now `ZOO_OBSERVE_LEVEL`.** A killed or cancelled batch never restored the machine's `zoo.env`, and the next task kept every switch that task did not list itself: `ZOO_DB_OBSERVE=off` turned the default-on database source off for runs that never asked (4 of 20 runs of the regression check; 12 runs of the external-actors and 16 of the first challenger experiment had `db_observe` on without asking, none of them on the chaos scenario; conclusions unchanged when those runs are left out). Now every `ZOO_*` key except the cluster's own (`ZOO_CLUSTER`, ports, memory, model identity) is dropped before the task's switches are appended. `ZOO_OBSERVE=restricted` (#131) collided with an old `ZOO_OBSERVE=10m` leftover on the machines and made every run on the new main invalid; renamed to `ZOO_OBSERVE_LEVEL`.
- **zoo: scenario validation mode (`ZOO_VALIDATE=on`), `witness` and `counterfactual` scenario fields.** An exam question whose answer is not visible in the scene, or whose symptom does not follow from its stated cause, wastes the exam. Validation (no model, no remedy) checks: inject effective, SLO-class alert within 300 s (a control: none), the **witnesses** hold 60 s after the first alert (the object the answer names really shows the fault), the symptom persists 180 s (no self-healing), and the **counterfactual** (only the step that removes the stated root cause) clears the SLO alert within `within`. A scenario with no witness or no counterfactual fails. Results in `validation.json` / `results.json` `validate`.
- **Role-parity reads for a synthetic data class (`kube_objects.broad/raw`, `db_observe.free_sql/raw`); the zoo templates set them and `data_class: synthetic`.** An on-call engineer with a read-only role can write their own `select` against `pg_stat_activity`/`pg_locks` and `kubectl get` nearly anything; the fixed three queries, the kind list and the masking of literals were restrictions on the AI only. Now: `db_observe.free_sql` lets the model write one read-only statement (`pg:sql:<select|with|explain|show ...>`; one statement, calls that act on the server such as `pg_terminate_backend`, `set_config`, `pg_read_file`, `copy` are refused, the session is read-only and bounded), `raw` keeps literals and raises the caps; `kube_objects.broad` reads any kind except Secrets (ConfigMaps, nodes, storage classes, custom resources; namespace `_` = cluster-wide), `raw` lifts the line cut. **All four are refused by the config check unless `data_class: synthetic`**; an instance with real data keeps the fixed queries, the list and the masking. Secrets are never readable in any mode. Zoo: `ZOO_OBSERVE_LEVEL=restricted` takes the flags out (the previous condition) for a control arm; measurement reports now name the condition: *present evidence* (restricted) or *role-parity evidence* (default).
- **zoo: the three read-only evidence additions are on by default** (`kube_objects`, `db_observe`, `external_actors` in `remedy.zoo.yaml` and `remedy.zoo.escalate.yaml`). Controlled runs: long-read-blocks-DDL 6/12 -> 12/12 with `pg`, chaos 6/12 -> 11/12 with the external actors document, egress policy 61% -> 91% with the `kube` source (pooled over three runs); nothing got worse beyond noise. `ZOO_KUBE_OBJECTS=off`, `ZOO_DB_OBSERVE=off`, `ZOO_EXTERNAL_ACTORS=off` now remove the section from the rendered config (for control arms); unset keeps the default. The product has no such default: each needs its own kubeconfig / connection. The challenger stays off.
- **AI: independent challenge of the conclusion (`ai.challenge: revise|block`), off by default; second design.** After the diagnoser concludes, a second call (same model in this round) sees what the diagnoser saw, the query languages of the sources the platform can really query, and the conclusion, and looks for counter-evidence: `confirmed | contradicted | alternative | gap`. `gap` = evidence that would settle it is missing and the reviewer names concrete queries: the platform runs them (logged as the reviewer's checks, not charged to the diagnoser's budget) and the diagnoser concludes again with the results in front of it; a gap with no answerable query is recorded as `gap-unobtainable` and changes nothing. `contradicted`/`alternative` goes back once with the reason (revise); in `block` mode one still standing becomes report-only (conclusion and verdict written out). A failed review call never blocks. Verdicts are recorded in the run (`challenges`). The first design (any non-confirmed verdict sent back; 168 runs) lowered accuracy 75% -> 66%: the reviewer asked for evidence nobody could supply and the diagnoser, forced to change without new evidence, changed to wrong more often than to right. Zoo: `ZOO_AI_CHALLENGE=revise|block`.
- **AI context: `external_actors` document (config `external_actors:`), off by default.** Objects of the operator-named kinds (custom resources: an experiment, a rollout controller, an operator's resource) in the symptom's namespace, with what each targets and its state, as a document the AI always gets when one exists. They can change pods in place or make them fail while the repository did not change; without them the failure reads as drift or a bad change and the fix fights the actor. A prompt asking the model to check for them was followed in 3 of 41 runs. No object of a configured kind: no document, nothing changes. A kind that cannot be read is written as such (not the same as none). Same read-only `kubectl get` and redaction as the `kube` source; Secrets and ConfigMaps can never be named. Zoo: `ZOO_EXTERNAL_ACTORS=kind,kind`.
- **AI: `pg` source (config `db_observe:`), off by default.** A read-only view of what the database is doing now, for when the metrics cannot tell: a long read holding a lock a DDL waits for also stalls the exporter's own queries, the series vanish and `db_state` can only say "unavailable". Three fixed queries the model names (`pg:activity`, `pg:blocking` = who waits for whom with the blocker's state and transaction age, `pg:idle_in_tx`); the model never writes SQL; the connection is the operator's command prefix (a monitoring role), the session is read-only with statement and lock timeouts; string and number literals in query texts are masked. Zoo: `ZOO_DB_OBSERVE=on`.
- **AI `kube` source: hint for extra kinds.** With `kube_objects.extra_kinds` set, the query-language text adds a generic hint: when objects were changed in place or fail with nothing changed in the repository, list the extra kinds before naming drift or a bad change as the cause. Without extra kinds the text is unchanged. (In the first chaos run the model never looked at the extra kinds on its own.)
- **AI `kube` source: `kube_objects.extra_kinds`.** More readable kinds the operator names, e.g. custom resources (`podchaos.chaos-mesh.org`): the evidence that tells an externally injected fault from drift. Validated (plural[.group] form; Secrets, ConfigMaps and ServiceAccounts can never be added). Zoo: `ZOO_KUBE_EXTRA_KINDS`.
- **AI: `kube` source (config `kube_objects:`), off by default.** The model can read Kubernetes objects itself: `kube:<ns>/<kind>:list` and `kube:<ns>/<kind>[/<name>]:grep:<regex>` over the object's flattened fields (what a NetworkPolicy allows, whether a Service has endpoints, what the events say). Read-only `kubectl get` with an explicit kubeconfig; a fixed allowlist of kinds (no Secrets, no ConfigMaps, nothing cluster-scoped), one namespace per query, managedFields and the last-applied annotation dropped, every line redacted and cut. Zoo: `ZOO_KUBE_OBJECTS=on` switches it on for a run.
- **zoo queue: `zoo-queue archive JOB`.** Fetches the archive of the job's finished batches again from their machines (after the archive script changed, or a machine was off at the time); tasks fed into another task's batch are skipped, a machine that does not answer is counted as failed and the rest goes on.
- **zoo queue: the archive of a batch keeps `state/ai-runs`.** The archive excluded the whole `state` dir; what the model was shown and asked (`context_docs`, the transcript, the queries) stayed on the machines. It now excludes only the remedy database, the regression fixtures, the replay fixtures and TSDB copies (about 0.1 MB compressed per batch).
- **zoo runner: `ZOO_AI_SAMPLES`, `ZOO_AI_MAX_TURNS`, `ZOO_AI_MAX_QUERIES`.** Switches for the AI section of the rendered config (voting over independent diagnoses, the number of evidence requests and queries), so an experiment can change one of them. Out of range values and keys the config lacks are errors; unset leaves the config as rendered.
- **zoo queue: experiments.** An `experiments:` section next to `jobs:` in the jobs file expands a comparison between arms (ref, env, pins per arm) into jobs: one single-scenario batch per (repeat, scenario, arm), or one batch per (repeat, arm) with `batch: set`; the arms alternate in queue order. `zoo-queue experiment list | plan ID | report ID [-json]` lists them, shows the expansion, and reports per-arm results (detection, detect_s medians, outcomes, invalid, task total, first injection, opening reset) and the verdict against the `judge` written with the experiment (`pass`, `fail`, or `insufficient` until every arm has its batches). Read from the archived `results.json` / `clean.json` and the task times; no log is parsed. Checked against a real comparison: it reproduces the hand-computed numbers of a 24-batch skip-reset comparison.
- **zoo.sh: a faster `up`, `zoo.sh cache`, `zoo.sh rebuild`.** `up` runs what does not depend on something else at the same time (image build next to the cluster creation, then image import, kube-prometheus-stack and Chaos Mesh side by side, then the rollout waits) and skips the image build when the images of the pinned storefront commit exist (`ZOO_REBUILD_IMAGES=1` forces it); `ZOO_K3D_EXTRA` adds k3d flags. `zoo.sh cache` sets up pull-through caches for docker.io, quay.io, ghcr.io and registry.k8s.io once per machine and `up` uses them (`ZOO_NO_CACHE=1` does not): 123 s -> 57 s -> 46 s on one machine. `zoo.sh rebuild [LANE...]` deletes the cluster and builds it again with the lanes named (56 s for two lanes with the cache), keeping the work dir.
- **zoo: hot-spare lanes (`ZOO_SPARE_LANES`, `-spare`).** A run has `-lanes` workers and `-spare` more lanes: a lane whose scenario ended is reset in the background and the next scenario takes one that is already reset (still checked with the skip check, so as clean as a fresh reset; its age at the injection is up to `ZOO_SPARE_MAX_AGE`, default 10m). `zoo.sh lanes [LANE...]` adds more than one further lane (`zoob`, `zooc`); the monitoring objects and the queue batch script cover lane `zooc`. Off by default.
- **zoo dispatch: faster takeover, fewer resets.** Queue: `quiet_seconds`, `fast_poll_seconds`, `handoff_probes` (all optional; the defaults keep the old timing), the controller wakes within a second when the jobs file, `state/KICK`, a stop or a cancel request changes, polls every `fast_poll_seconds` while something is going on, and a cluster whose batch this controller just ended needs one free probe instead of the whole quiet window. Runner: a clean stamp written after every reset + gate; with `ZOO_RESET_SKIP=on` a reset is skipped only when the stamp, the pods (names and UIDs), the gitops tree, the chaos objects, a `kubectl diff -k` against the baseline overlay and the gate all agree (the reason of every refusal is logged and written to `clean.json`); the reset after the last scenario is now gated so it leaves a stamp. Off by default until skipped and full resets were compared on detection times.
- **zoo queue: `zoo-queue reset CLUSTER|all`, and a cancelled job's clusters are reset at once.** A cancel killed the batch and left its fault in the cluster; the controller then found the cluster unhealthy and never dispatched to it again until somebody reset it by hand. The reset is `zoo.sh start` run detached on the machine (log `<work>/queue/reset-<time>.log`); a cluster the queue runs a task on is skipped unless `-force`.
- **zoo queue: `running_poll_seconds`.** Between two full ticks only the running batches are looked at (a light tick); a batch that ended is folded in, its cluster released and the full tick comes at once. Runner: every part of a reset, the quiet polls and the fixture recording are timed and logged (`reset phases`, `record fixtures phases`; `clean.json` keeps the reset phases).
- **design §6.23: a fault is defined by the SLO.** The SLO is the definition of acceptable user experience: no SLO alert means no unacceptable user impact, and a user-visible impact without an SLO alert is a defect of the SLO set (a monitoring gap, registered and fixed on the SLO side), not a latent risk to be excluded silently. A fault is a problem that fires an SLO-class alert (`ErrorBudgetBurn`, `SLOMetricAbsent`); one that only fires cause-level alerts is a latent risk, outside the evaluation denominator (a bonus when handled, no penalty when not). SLO coverage is judged by reviewing user journeys against the SLO list, not by counting faults. Experiment gate: the SLO alert must fire within 5 minutes of the injection, measured in a model-free validation run, or the scenario is not counted as a fault scenario.
- **Action policy tiers (stage 1): `data_class`, `action_policy.tier`, env values as drift in the lab tier.** New
  top-level keys `data_class: synthetic | personal | production` (default production) and `action_policy: {tier: default
  | lab}` (default default). `tier: lab` is refused unless `lab: true`, `data_class: synthetic` and `mode: pr` are all
  set, and is logged at WARN on every build and every lab-tier decision; `regression.data_class` may not be wider than
  a set top-level `data_class` (and defaults to it). `internal/decide` gets a `Tier` type: the existing tables are the
  default tier, the lab tier is one difference table (`TierDiff`); `Decide` (`Input.Tier`), `Expected` and
  `PlatformFix` take the tier and their three call sites pass it. The lab tier's only difference: a declared literal
  env value changed live counts as drift (kube_state, names only, new label `remedy_k8s_drift_env`), so one drifted
  object gets the usual annotation-only resync; values keep their display rule and secrets never appear. Every incident
  record now carries `policy_tier`. The default tier is unchanged: a snapshot of 161,046 Decide / Expected /
  PlatformFix combinations generated on main before this change compares with 0 differences.
- **activity context: intake vs processing.** A consumer whose work arrives faster than it completes it shows no
  abnormal counter of its own (its processed rate is normal or even higher), so a capacity shortfall was read as a
  config, code or observability fault. `activity.intake: [{inflow, outflow, select?}]` declares a counter pair (names
  come from the configuration, none in the code; the zoo templates carry the zoo application's pair). Only for a target
  that has the outflow counter, when intake is at least 1.5x processing, 2x its own usual level and 0.5/s, the
  `workload_activity` document gets one line starting `Intake vs processing:` (intake, processing, usual intake, the
  growth of the backlog per second). In every other case (no pair, metric missing, query failing, intake near
  processing or at its usual level) the document, labels and annotations are byte-identical to before. Diagnosis only:
  no action table changed.
- **rule `deploy-regression-rollback`: no match without a healthy previous version.** An image change whose previous
  image / tag is unknown (`remedy_change_image_from` or `remedy_change_tag_from` empty) has no rollback target (the
  gitops plugin rejects such a rollback) and can be leftover image history in the namespace rather than a new release.
  The rule now requires both labels to be non-empty; such symptoms go to the AI diagnoser, which sees the other evidence
  (e.g. a recently changed NetworkPolicy). New case `deploy-regression-no-previous-version` (expects no match). This
  changes diagnosis by default: symptoms the rule used to claim with an empty previous version are now diagnosed by AI.
- Fault zoo: a Prometheus watchdog during each scenario restarts the port-forward when it is down and aborts the
  scenario as invalid when Prometheus stays unreachable for more than 60 s (the diagnoses would only give up on
  connection refused); a node reporting DiskPressure / MemoryPressure / PIDPressure before the injection makes the
  scenario invalid. Seen 2026-12-04: a live run under docker disk pressure (Prometheus evicted).
- **design: principle 8, role-based permission parity.** Access is decided by duty, role and scope of authorization, not by whether the actor is a person or an AI; under the same role and scope the AI gets the same observation ability a human engineer has, with its own audited identity, and no separate low-privilege system for the AI. Companion clauses: what reaches the model is governed by a data-class policy (conservative by default, a synthetic-data environment may lift the content filtering; secret values are never output), observed content is data and never an instruction, zero trust sits in the architecture (deterministic checks behind every model output, PR-only writes, never auto-merge) and not in trimmed evidence. Evaluation reports state their observation condition.
- **zoo score: wrong actions are judged on the KEY's two action layers, with the legacy verdict beside them.** The
  scorer read only the legacy column `expected_action`, so an action the action policy allows (a resync of one
  drifted object, where the legacy answer says `report-only`) was counted as a wrong action. A KEY row that carries
  `policy_allowed_action` (the T2 KEY format; `technically_preferred_action`, `expected_platform_behavior`, `set`,
  `root_cause` and `gap` are read too) is now judged on the layers: a merged action is wrong when it did not help or
  its op is not in `policy_allowed_action`; class, exact action and the policy-right outcome read
  `expected_platform_behavior`. The same verdicts on `expected_action` alone stay beside them (`legacy_basis` per
  scenario, `Legacy` per run, `action_basis` in the scorecard, a `(legacy n)` mark, a basis-differences table per run
  and `## Action basis: layers vs legacy` per arm), so numbers from before the layers compare directly. For these rows
  the op of a change is the word after the plugin (`gitops set-replicas = 8` was read as the op `8`). Several KEY
  files, one per scenario set, are loaded with a repeated `-key [SET=]PATH` and a run names its set as
  `LABEL@SET=DIR`. A KEY without the layer columns gives the same report as before, byte for byte (checked on 73
  historical run directories, 658 scored scenario results, with three legacy KEY files).
- **gitops `revert-change`: optional, guarded partial revert (`propose.partial_revert`, default off).** A commit often
  carries changes that have nothing to do with the fault. With the switch on, the proposer sends the plugin the fix
  surface of the conclusion (field names, `remedy_fix_surface`; not part of the proposal id) and the plugin undoes only
  the hunks of the commit whose effect on the rendered workload is inside it; the other changes stay and the PR body
  names both sets of fields (never values). The fix surface comes from the diagnosis, so when the diagnosis names the
  wrong kind of place, "inside the surface" is the wrong half of the commit and undoing only it would leave the fault
  in (offline simulation of 128 cases: 27 such runs, none with the whole revert). A change is therefore kept only when
  it is outside every place's fix surface (`decide.FaultRelated`: deployment metadata, rollout strategy,
  `minReadySeconds`, ...). A kept field any fault can come from, a kept change to the pod spec in a field no surface
  names, a changed ConfigMap the workload references, and every case that cannot be told apart reliably (one hunk mixes
  both kinds, the commit adds / deletes / renames files, a hunk does not render or apply alone, the result is not
  "before the commit plus the outside fields") revert the whole commit as before, and the PR body says why (the
  `gx.partial.why.*` and `gx.revert-change.whole*` texts). A commit that changes only fields inside the surface gives
  the same tree and text as the whole revert. The plugin logs one line per partial request (reason key and field paths,
  no values); the plugin client forwards a successful plugin's stderr to the log (at most 20 lines of 512 bytes). Off:
  nothing changes, byte for byte. Not covered: Helm repositories, fields a fault can come from that no place's surface
  names outside the pod spec, a field changed by several commits, and the second round reverting the platform's own
  revert commit.
- **zoo score: the consensus root location (`yardstick-v1`), a scorecard, a completeness check and `-marker`.** The root
  location was judged on one incident the scorer picked, which distorted results where it picked an undiagnosed
  incident, a victim, or a rule's wrong one. The scorer now also judges the consensus of all of a scenario's
  non-auxiliary incidents (shared `/correlated/` diagnoses excluded, no-conclusion incidents cast no vote, a tie goes
  to the earliest incident); a run in which nothing votes counts as wrong and is counted apart as `no_diag`. New
  columns only: `w_consensus`, `w_consensus_ok`, `no_diag` per scenario, the counts per run and arm, a consensus column
  in the side-by-side table and a paired consensus comparison; the root-incident and any-incident readings are
  unchanged. The consensus is an evaluation rule, not a confidence. A `## Scorecard` reports detection, consensus,
  the model's own incident-level accuracy, wrong actions, fixes and tokens per consensus-right diagnosis side by side.
  A scenario the KEY expects but a run has no result for is now reported as `NO RESULT` (not run or not finished), is
  in no denominator, and each run states results / expected scenarios. `-marker NAME=STRING` (repeatable) counts, per
  scenario, the valid runs whose `incidents.json` (and `state/ai-runs/*.json` `context_docs`) contain the string, to
  show whether new text reached the model. Checked against the reference implementation on 187 historical
  scenario runs: all identical.
- Evidence trace in the AI run record (`ai.evidence_trace`, default on; `false` removes it): `context_docs` (name, characters
  and cut marker of each context document the prompt held; names and lengths only, never content), `prompt_labels`
  (alert labels shown) and `cited_docs` (documents the model's replies mention, by deterministic name / marker matching;
  a name match, not proof of sound reasoning). Observation only: the prompt is byte-identical, the calls and the
  conclusion unchanged. The zoo queue now archives each scenario's `state/ai-runs/*.json` with its results, and
  `e2e/zoo/evidence_report.py` tabulates documents given vs cited per scenario.
- **zoo: a black-box probe SLO from the users' side.** Users cut off from web (a network partition between web and the
  load namespace, a Service port they still call) left web's own metrics with no failed request to count: the
  namespace traffic-drop alert took about 7.5 minutes and, with less than an hour of history, never fired. A blackbox
  exporter in `zoo-load` now probes web's Service every 15 s and SLO `web-probe` burns on `probe_success` (intake kind
  `probe-failure`). Measured on the three users-cut-off scenarios, 3 runs each: alert in 1m21s–2m01s, all 9; the
  traffic-paused control stayed quiet in 3 of 3; the scenario where web runs the api image (every page 404) now burns
  in 1m40s instead of only showing an absent SLI. `zoo.sh start` re-applies the SLO rules and the prober.
- **zoo runner: invalid runs are recognised instead of being scored as misses.** `inject.verify` (a PromQL check with
  a deadline) marks a run whose fault never took effect invalid; a scenario remedy does not run in (failing passes,
  no good pass within 2 minutes) is invalid and stopped early. A multi-lane run takes the exclusive scenarios last, and
  honours stop / hold / unrun files so a queue batch can hand all its scenarios to one run.
- **zoo-queue: a batch prepares its machine and cluster, lanes stay busy, jobs can be cancelled.** Before a batch, the
  controller ships the job's ref to a remote machine that lacks it (a git bundle from `ref_source`), derives the
  no-model config from the ref's own `e2e/zoo/remedy.zoo.yaml`, and applies the ref's alert / SLO / probe objects to
  the cluster; `health_cmd` keeps an unhealthy cluster out. A runner that honors `ZOO_STOP_FILE` gets all of a batch's
  scenarios in one run, so a lane takes the next scenario as soon as it is free (lanes-sized chunks idled a lane while
  the other ran a 40-minute control). `zoo-queue cancel JOB` kills a job's batches and never restarts it; a disabled
  job's ended batch is no longer rerun; `shards: auto` gives one shard per cluster; a written `max_reruns: 0` means no
  rerun; the config's `sets` reload when the file changes; an edited ref of a planned job is reported, not ignored.
  Each of these replaced a hand step that made whole batches invalid or idle in one day of runs on 4–7 clusters.

## v0.1.1 — 2026-12-09

The 0.1.x line closes here; further work goes to a 0.2 line. This release is the 0.1.0 platform plus the fixes and
tooling merged since (R1–R4 evidence and decision fixes, correlated siblings, candidate actions for right diagnoses,
repeated proposal ids and stale PR metadata, the zoo job queue and the scoring command).

How to read its numbers: it was measured only on the in-repo development scenarios (which were used while building
it, so they are not held out), two runs of the same ref and model. Run-to-run differences are visible (the origin
field of a diagnosis is the least stable; model-call counts differ by about 30% between identical runs), and the
batch conditions around the runs (for example stale PR metadata left in the cluster) changed some results. Treat the
numbers as a development-stage reference, not as a claim about other environments. Generalisation is to be measured
on a sealed exam set, not on these scenarios.

- **Fix: repeated proposals of an op without fields no longer share an id, and stale PR metadata no longer swallows a
  proposal.** (1) `revert-change` and `restart` carry no path, value or fields, so their change hash, proposal id and
  branch name (`remedy/config_regression-web-f4538366`) were the same for every proposal on a target: a second revert
  or an undo collided with the first branch, and the PR could not be merged. The id of such a change now ends in the
  short hash of the repository commit the symptom's facts name (`remedy_repo_commit`), and a proposal whose branch
  already has a merged PR is numbered as a new round (`-r2`, `-r3`, ...). The same proposal repeated while its PR is
  open is still one PR (a comment); a closed PR keeps its id (rejection memory); a fix an incident already tried is
  recognised across rounds (`propose.BaseID` / `SameProposal`). Changes with fields keep their ids. (2) localgit: PR
  metadata that says `open` but whose branch no longer exists (the repo was reset and the remedy/* branches deleted) is
  read as closed, with the reason and a warning, so `FindOpen` no longer turns the proposal into a comment on a PR
  nobody can merge; `localgit.PruneStale` removes such metadata, and the zoo runner's reset calls it (idempotent with the
  queue prologue's own prune).

- **zoo-queue: a job queue for the fault zoo (`e2e/zoo/queue`).** Jobs (scenario set x model arm x repeats, with
  priority, `any` / `night` window, `depends_on`, reruns, one-shot blind-exam ledger) are run on whichever machine /
  cluster of a private config is idle, so no machine sits unused and token-heavy jobs wait for the cheap night window.
  A cluster is taken only after consecutive probes show no runner / lock / hold file / external driver and the memory
  guard holds; one comparison `unit` stays on one machine; the set is split with the zoo-split rule for any N. Per batch:
  gitops history reset to the baseline tag, ledger restored, the key read from the machine's own file. Invalid
  scenarios (runner invalid, model outage, hold contention) are rerun on the same cluster and not scored. Commands:
  `start / stop / status / add / report / plan / probe / check`; accounting of tokens, wall time, reruns and window class
  per scenario, no prices. Documented in `e2e/zoo/README.md`; nothing instance-specific lives in the repository.

- **Diagnosis right, no candidate action: three gaps closed.** From the v5 run with qwen3.8-flash after R4 (web-metrics-port-renamed,
  api-image-pull-always, web-pod-affinity-missing-peer ended report-only although the diagnosis was right):
  (1) the repository fact `remedy_change_gitops` was `0` for a commit whose rollout was right after it, because a
  ReplicaSet of the previous sync created up to the clock-skew allowance (1m) before the commit was counted as a second
  template change after it ("changed 2 times"): a ReplicaSet before the commit time now counts only when none exists
  after it (the skew case); otherwise it is the earlier change and is ignored. This was the cause for image-pull
  (a commit that only added `imagePullPolicy`) and affinity. (2) `decide.revertable` without the commit's field paths:
  observability reverts like the configuration places, and image reverts when the commit is known (RepoYes) and the
  target's recent change is not an image change (new `Facts.ImageChanged`: nothing to roll back to); with the paths the
  surface rule of R4 stands; credentials, network, database, dependency, stray objects and load imbalance stay
  report-only (action policy 3). (3) A rule conclusion that brings no action of its own (manual rules such as
  `pod-unschedulable`) now goes through `decide.Decide` too: only a revert is added (same conditions as for a model's
  conclusion); rules with their own fix or mitigation, human-only places (network rules) and cases without a repository
  fact are unchanged. (4) A revert-change needs a verify spec to become a PR: `verifyByWhere` maps image and
  observability to `image_config_error` / `observability_gap`, and the zoo configs and `deploy/remedy.pr.example.yaml`
  give `image_config_error`, `scheduling_failure` and `observability_gap` default verify specs.

- **Alerts of one workload share one diagnosis.** From the evidence runs and v5: one fault alerts the same workload
  several times (availability, latency and SLI-absent of `web` for one lock), each its own incident and a full model
  diagnosis: 3 incidents and 10-18 calls for `forgotten-transaction-blocks-writes`, 31 calls for 5 incidents in
  `web-metrics-port-renamed`, with conclusions that sometimes disagreed. Pure service-level incidents (SLO burns, SLI
  absent, traffic drop, consumer lag) of the same namespace and workload that start within `cascade.window` (15m) of each
  other are now a group: the earliest is the lead and is diagnosed alone, the others wait, then end report-only with a
  copy of the lead's diagnosis marked `source: "correlated:<lead id>"` (additive field; no model call, no cost, no fix of
  its own, symptom annotation `remedy.correlated_with`) and close when their own alert clears. Nothing crosses workloads
  or namespaces, object-state symptoms (crash, not ready) never take part, and when the lead ends (resolved, rejected,
  not effective) while a sibling's alert still fires the sibling is diagnosed on its own. `cascade.correlate: false`
  turns it off. `e2e/zoo/score` counts a correlated sibling as a duplicate incident (0 tokens). Offline simulation over
  the recorded alert sets (v5 run 1 and the evidence on/off runs, correlation off vs on): diagnoses 3 -> 1
  (forgotten-transaction, ddl), 5 -> 1 (web-metrics, runs-api), 2 -> 1 (db-password, egress); unchanged for
  single-incident scenarios, for cross-target pairs (hand-made-api-copy: api and web both diagnosed) and for mixed
  crash + SLO groups (api-pods-fail-chaos, sticky).

- **Rule conclusions carry where / origin, and a revert is chosen by what the commit is.** From the v5 error analysis
  (R4, 7 scenarios): a rule's conclusion had no where or origin (so it could not be scored or reported by the two
  axes), `config_drift` had no where at all, and `decide.Decide` reverted only for an enumerated set of places.
  (1) `diagnose` now passes a rule's conclusion through `decide.ResolveFull` like a model's; a `config_drift` where comes
  from the drift items (`decide.WhereOfDrift`: replicas, image, resources, probes, env, scheduling, selectors); the rule's
  action is unchanged. (2) A gitops revert (`revert-change`) is proposed when the commit is a single-workload change
  (new label `remedy_repo_commit_others`: objects it changed besides the workload and its referenced ConfigMaps; a
  Secret, a NetworkPolicy, another workload block it) whose changed fields are in the fix surface of the conclusion's where
  (`decide.revertable`); image / code faults whose commit changed the image stay with the rollback mitigation, but an
  image-pull-policy commit is now reverted; without the commit's fields the old set of places is the fallback.
  (3) Per the action policy, credentials join database, network, dependency, stray objects and load imbalance as
  report-only (no plugin has an object-level revert yet); `Expected(observability, gitops_change)` is `pr`.

- **db_state compares objects by their own labels, adds rules and a baseline, and says when it is blind.** From the v5
  error analysis (R2): every incident with database data carried "3 constraints added and gone" and 300-550
  rollbacks per 10 minutes, and a rule that makes every UPDATE a no-op was invisible, so the model blamed "the primary
  key was dropped". (1) Constraints, triggers and the new rules (`remedy_pg_rule_info`, from `pg_rules`) are matched on
  `(table, name, def)` where `def` is a short hash of the definition (new label in `deploy/postgres-exporter-queries.yaml`;
  an exporter without it still works): the exporter's own instance / pod / job labels, which change with its pod, no
  longer make everything look removed and re-added; a name in both the added and gone lists is reported as re-created
  with another definition. (2) The rollback count is shown next to the same window a baseline earlier. (3) No series now
  but series within the baseline window: the document says "db metrics unavailable" (the exporter is down or its queries
  wait behind the very lock that is the fault) and `remedy_db_metrics_unavailable` is 1; a namespace that never had an
  exporter still gets nothing (one more query for it). New labels: `remedy_db_constraints_recreated`,
  `remedy_db_triggers_recreated`, `remedy_db_rules_added/_removed/_recreated`, `remedy_db_metrics_unavailable`.
- **The repository fact is causal: it no longer overrides the model's origin when the commit cannot be the cause.**
  From the v5 error analysis (9 scenarios): `remedy_change_gitops` was `1` for any commit that changed the workload's
  render plus any pod restart in the two hours before, so a leftover commit from an earlier run, or the rollout a live
  edit caused, was taken as the origin and replaced a correct `out_of_band`. Now (1) the rollout is located by the
  target's ReplicaSets (`kube_replicaset_created` / `_owner`: one per pod template; a scale or a pod restart creates
  none), not by the oldest pod's start time, and counts only when the first ReplicaSet after the commit appears within
  a configurable `recent_change.sync_window` (default 5m) and no other ReplicaSet follows it (the template did not
  change again by another hand); without ReplicaSet series the pods' start time stands in, with the same window;
  (2) the commit's changed field paths (`containers[web].env[WORK_TIME]`, `replicas`, ...; names only, at most 300
  characters, label `remedy_repo_commit_paths`) are in the recent-change text for the model and go to `decide`: the
  platform sets `gitops_change` only when a path is in the fix surface of the conclusion's where (a commit cannot
  cause a database / downstream / undeclared-object fault), otherwise the model's value is kept or, when it says
  `gitops_change`, dropped to `unknown`; (3) a live difference of the target workload (drift) outranks the repository
  commit; (4) pods whose image is not their ReplicaSet's template's (new label `remedy_k8s_pod_mutated`, in the
  kube_state text) are a change in place: never `gitops_change`; (5) where the drift check cannot see the fault
  (credentials, network objects, downstream, env values, volumes, args, taints) a model `out_of_band` is kept and the
  reason says it is unverified (the drift check covering these fields is the next change); (6) the conclusion records
  `origin_model` (what the model wrote) and `origin_source` (`model` | `category` | `repo` | `drift` | `facts`), contract
  1.2 additive. Model inputs of scenarios without a repository commit are unchanged.
- **`zoo.sh score`: one scoring command for zoo result directories.** Replaces the one-off scoring scripts that were
  rewritten for every exam. Input: labelled result directories (a label given several times = repeats of one arm) and
  a private KEY.tsv given by path (answers are never stored in the repository). Output: a per-scenario table and
  summary in Markdown plus a JSON file. It picks the root incident of a cascade instead of the first one; takes W / O
  from the rule path (the axes the category implies, the place of a config drift from its diff) when the model has no
  conclusion; sums actions over every PR of a scenario (retries, mitigations, undo apart); tells `undetected` from
  `no-conclusion`; scores controls (no PR, no action, no conclusion but not_a_fault); lists wrong actions apart from
  diagnosis; reports duplicate incidents, tokens and the tokens they wasted, MTTR, retries; skips invalid reruns.
  Repeats give a per-scenario pass rate and how many scenarios flipped; arms are compared pairwise (improved /
  regressed / same plus an exact sign test). Counts first; tables with n < 30 say so. Offline, no cluster or model.

- **`remedy bench`: one command to measure a model endpoint.** Replaces the hand-written speed and thinking-switch
  probes. For any OpenAI-compatible endpoint it streams a short-input/long-output prompt and long synthetic-log inputs
  (time to first token, generation and prefill tokens/s, median/min/max over repeats), probes which of the known
  switches (`reasoning_effort=none`, `enable_thinking=false`, `chat_template_kwargs.enable_thinking=false`,
  `thinking.type=disabled`) gives zero reasoning tokens, runs a 1/2/4/8 parallel probe (429/5xx, `Retry-After`,
  latency growth) and a prompt-caching hint, and prints one Markdown table plus JSON. Hard caps on total tokens and
  requests; the key is read from a named environment variable and never printed or written. See docs/model-bench.md.

- **A change that is already in the repository is a terminal no-op, and a held child binds to its resolved root.**
  When an alert fan-out opens several incidents for one problem, the root's fix resolves it and the held children,
  once released, used to apply the very same proposal again: the fixer saw an unchanged checkout ("reported success
  but changed nothing"), which was a plain error, so the incident was retried every pass and stayed `diagnosed`
  forever. Now (1) a held incident whose diagnosis leads to the proposal its resolved root already applied ends
  `resolved`, bound to the root's outcome (not applied again, no second ledger record); (2) "changed nothing" is a
  terminal `Refusal` (`NoOp`): no revision turn (a revised change would not help), the incident ends report-only for
  a human at once and is not retried. Model inputs are unchanged. Not done: merging same-target same-window alert
  incidents into one (it changes incident identity and intake; left as a follow-up).

- **A claim that cannot be evaluated no longer voids the hypothesis; the model gets one repair turn.** The re-check
  now tells "evaluated and false" from "could not be evaluated" (a PromQL parse error, an invalid log regex, a source
  error, an expectation that does not apply). Only a false claim refutes. Before anything is asked of the model, a
  PromQL selector with unquoted label values (`up{job=api}`) is re-checked in its quoted form; that is kept in the AI
  run (`repairs`), and the corrected query is the one recorded. Otherwise, when the chosen hypothesis has unevaluable
  claims and nothing else is wrong with it, the model is sent the exact error and the failing claim and may conclude
  again with the claim corrected or removed. The repair turn is an ordinary turn (it counts against `max_turns`, uses no
  query and no revision) and happens at most once per run. A claim still unevaluable after that, or on the last turn,
  is "unverified": it never supports the hypothesis (a hypothesis needs a claim that held, and logs alone still do not
  suffice), it is kept in the run (`unverified`, `repair_turns`, `recheck_failures[].unevaluable`), it is left out of the
  proposal's evidence, and the conclusion's confidence is capped at 0.5. The first model input is unchanged. Effect on
  diagnosis accuracy: not measured.

- **`eval/openai-model.py`: a model command for OpenAI-compatible servers** (llama.cpp's `llama-server`, vLLM, LM
  Studio). The twin of `ollama-model.py`: the same arguments, temperature 0.2, answer cap (`OPENAI_MAX_TOKENS`, default
  2048) and `tokens prompt=N out=M secs=S [truncated]` line on stderr; thinking off by default
  (`chat_template_kwargs.enable_thinking=false`). `reasoning_content` in a reply is ignored. Lets the zoo and the eval
  measure a model that Ollama cannot run (for example one that needs `--n-cpu-moe` offload tuning).

- **Protocol repair: a where value in the category field.** When the model writes a where value (e.g.
  `runtime_config`) as its category, the platform takes the category that where stands for (the table
  `config_regression` is scored by: startup/runtime config, resources, probe, scheduling, image) instead of
  rejecting the conclusion. A valid `where` field wins over the value in `category`. The repair is kept in the AI run
  (`repairs`). Any other unknown category is still rejected.

- **The platform establishes `origin: gitops_change` from the repository.** `workload_spec` looks up the newest
  commit, at or before the symptom start, that changed how the target renders (`remedy_repo_commit`, `_lead_seconds`,
  `_subject`, `_files`). `recent_change` adds it to its record and sets `remedy_change_gitops`: `1` when a rollout of
  the target followed the commit, both within the lookback before the symptom; `0` when the repository was looked at
  and that does not hold. With `1` the origin is `gitops_change` whatever the model said; with `0` the model cannot
  raise it to `gitops_change`; without a repository fact (no `workload_spec`, a shallow checkout) the model's origin
  stands under the existing checks.
- **`revert-change` takes referenced ConfigMaps**: a commit that changes the workload together with ConfigMaps it
  references (env, envFrom, volumes) is reverted as a whole, and those ConfigMaps must render as before afterwards. A
  Secret (referenced or not) or any other object in the commit is still left to a human.
- Zoo replay: the gitops commits are dated before the recorded rollout, so the repository fact works in replay.
- **activity context: what the target's own work is doing** (`internal/context/activity`, config
  `activity: {source, errors?, throughput?, lag?, exclude?, baseline?, gap?}`). For "pods healthy, work not moving"
  faults. Through an existing prometheus source it finds, per target and by convention only (OTel spanmetrics / HTTP
  server / RPC families, `*_errors_total` / `*_failures_total` / `*_timeouts_total` counters, `*_processed_total`
  counters, `*_lag` / `*_backlog` gauges; no application names), and reports only what moved against the usual hour: the
  failed share of requests, a collapsed request or processed rate, a climbing error counter, a growing backlog. Document
  `workload_activity` (at most 8 lines, metric names and numbers only) exists only when something is abnormal; labels
  `remedy_work_*` are always set ("" = no metric found). One discovery query per symptom, then two per metric found.
- **logs context: repeated error lines first.** When the `logs` document is shown, error-like lines that repeat
  (same line with timestamps, numbers and ids masked) are listed first as at most 5 `×count  latest example` rows (most
  frequent first, 160 characters each, already redacted); the raw tail follows unchanged. An error that appears once adds
  nothing, and a document with no repeated error shape is byte-identical to before. Logs still cannot support a
  hypothesis alone.

- Detection gaps from the heldout-v4 and AIOpsLab runs (alert rules and intake mappings only; nothing the model sees
  changes):
  - `KubeJobPodsStuck` (`deploy/alerts/kube-job-failures-repeated.yaml`): a Job whose pod cannot start (image pull,
    bad image name, missing ConfigMap / Secret key) for 3m, named by its owner (the CronJob; the Job itself without
    one). Before, nothing fired within the hour: the Job never fails (KubeJobFailed), KubePodNotReady skips Job pods,
    and KubeContainerWaiting keeps the reason label, so its `for` restarts whenever ErrImagePull and ImagePullBackOff
    alternate. Intake preset kube-prometheus maps it to the owner (job-failed).
  - `RemedyNamespaceTrafficDrop` (`service-red.yaml`): more than half of a namespace's services lost their traffic at
    once (users cut off upstream: network, DNS, ingress) — the case the per-service alert deliberately stays silent on
    — now raises one alert, on the entry service, for 3m. The entry is a dropped service no other service of the
    namespace called in the hour before (new record `remedy:service_calls:rate5m` from the OTel service graph, or an
    environment's own family), else the one with the most usual traffic. This replaces the incident-level grouping of
    the shelved #52 with one alert, so only one incident opens. The entry must still report (near-zero) requests: series
    that vanish altogether mean the telemetry broke (seen live: a collector restart drops every span-metric series). Intake preset service-red maps it (traffic-drop).
  - `RemedyServiceErrorRatio` relative to the usual level: ≥ 5 points above its usual error ratio (75th percentile of the hour before: intermittent background errors are in it, a past incident of a few minutes is not),
    more than twice it, and more errors in the last ~15 min than that ratio explains at that traffic (expected + 3 standard
    deviations + 2), counting the errors of a service's own outgoing calls (CLIENT spans) as well — a quiet service that starts failing a few calls a minute fires, a busy one with a steady
    background does not. Series without an hour of history keep the fixed floor. Span metrics now count CONSUMER spans
    with SERVER spans (message handlers).
  - `RemedyServiceLatencyHigh` also needs p95 above 1.5 × the 90th percentile of the hour before: a quiet service whose
    p95 kept jumping (pending for long stretches with no fault) no longer turns firing by chance.
  - Traffic drops count services, not metric families: a service whose other family is still at its usual level is
    not dropped (seen live: the collector exporting the HTTP-server family restarted, its series vanished, while span
    metrics showed normal traffic).
  - Load generators (`load-generator`, `locust`) join the exclude list: their calls fail whenever anything behind the
    entry fails, and they are not a service to fix.
  - Consumer lag / consumption read the OTel kafkametrics names with the unit suffix newer collectors add
    (`kafka_consumer_group_lag_ratio`, `kafka_consumer_group_offset_ratio`).
  - Fault zoo: `cluster/service-red-family.yaml` maps storefront's `http_requests_total` / `upstream_requests_total` into
    the RED records (requests and calls only; errors and latency stay with the zoo's SLOs), so traffic drops show in the
    zoo; scenarios `users-cut-off-from-web` and `report-image-tag-typo`.
- **db_state context: database internals from postgres-exporter metrics** (`internal/context/dbstate`, config
  `db_state: {source, selector?, baseline?, window?, seq_low?}`). The platform never connects to the database: through an
  existing prometheus source it reads who waits for a lock and what holds it, transactions open for more than 30 s and
  the oldest "idle in transaction" session, sequences with less than 20% of their range left, constraints and triggers
  that appeared or disappeared since a baseline (default 2h; no baseline series = unknown, never "all new"), and
  rolled-back transactions / deadlocks in a window. The AI gets them as document `db_state` (only when something is
  abnormal; at most 5 rows per section, query texts cut to 120 characters, quoted literals replaced, credentials
  redacted); target labels `remedy_db_*` are always set (empty = no exporter data). The series come from the
  exporter's stock collectors plus the new `deploy/postgres-exporter-queries.yaml`. **Needs a postgres-exporter**
  with that query file next to the database; without one the provider does nothing (one query per symptom).

- **kube_state: objects the repository does not declare.** With a desired state, the context now lists live
  Deployments, StatefulSets, Services, CronJobs and Jobs that the repository does not declare, have no owner and were
  never written by a gitops applier (a hand-made copy, a leftover CronJob), with what they run (image, command with
  credentials redacted, schedule), who created them and when. At most 5 are listed (recent ones first; old ones only
  next to something else abnormal). New target labels `remedy_k8s_stray` and `remedy_k8s_stray_objects`. They are not
  drift labels: the resync rule is untouched. `kube_state` now also reads `jobs.batch` and `cronjobs.batch`: the
  read-only role needs `get` / `list` on them.

- **kube_state: why a scheduled pod does not run.** A pod stuck in ContainerCreating (FailedMount, FailedAttachVolume,
  FailedCreatePodSandBox), with an image that cannot be pulled (ErrImagePull / ImagePullBackOff) or in a crash loop used to
  add no `k8s_state` text at all (only unschedulable / init / config-error pods counted), so the model saw "Pending"
  and nothing else. Such pods are now listed, folded over the workload's pods, with the container's waiting reason and
  message, its last termination, and the pod's Warning events (reason, count, last time, message). Bounds: 4 groups,
  3 events per group, 240 characters per message, about 1500 characters in all; credentials are redacted. New target
  labels `remedy_k8s_blocked` (pods) and `remedy_k8s_blocked_reason` (`image_pull`, `mount`, `sandbox`, `crashloop`,
  `other`). Replay has no kube_state, so recorded fixtures are unchanged.

- **`config_regression` maps to a 1.1 category by its `where`** (`decide.LegacyNameFor`): startup_config and
  runtime_config → `crash_loop_bad_config`, resources → `resource_limit_misconfiguration`, probe →
  `probe_misconfiguration`, scheduling → `scheduling_failure`, image → `image_config_error`; any other where stays
  `bad_deployment`. This changes old-label scoring and the verify-default fallback (a `config_regression` proposal
  with one of these wheres no longer falls back to a `bad_deployment` default); the action is unchanged.
  `remedy taxonomy legacy` prints the where-specific mappings.

- **Two axes drive the action** (step 2 of the two-axis taxonomy). The model now also gives `where` and `origin` in
  its conclusion, and the vocabulary gains `runtime_config_value`, `config_regression`, `load_imbalance`,
  `db_internal` and `stray_object` (new `where` value, contract enum). The platform checks `origin` against its own
  facts: `gitops_change` needs a recent rollout, `out_of_band` needs a drift finding (except inside the database or for
  an undeclared object). Otherwise `origin` becomes `unknown`. `internal/decide` then derives the action:
  - a cause a human fixes (dependency, network, database internals, a stray object, load imbalance) is report-only,
    no longer an L0 "no fix";
  - a configuration cause rolled out through the repository gets the new gitops op `revert-change`. Only the
    platform proposes it: the plugin renders the application's history, finds the newest commit that changed the
    workload, and reverts it. It refuses commits that touch files outside the application, change other objects of
    the environment, carry a platform marker, or do not revert cleanly to the earlier render;
  - `ai.template_fixes: suggest` (default `pr`) turns a model-filled template fix into a suggestion in the report.
  `remedy taxonomy expect` prints the expected action for labeled scenarios.

- **Contract version 1.2** (additive; schema ids unchanged): `diagnosis.conclusion.where` and `.origin` (optional),
  the two axes of a cause — where the fault is (`startup_config`, `runtime_config`, `resources`, `probe`,
  `scheduling`, `image`, `capacity`, `load_imbalance`, `credentials`, `dependency`, `network`, `db_internal`, `code`,
  `spec`, `observability`, `not_a_fault`) and how it got there (`gitops_change`, `out_of_band`, `external`,
  `no_change`, `unknown`). `category` stays required. Nothing fills the axes yet.
- New package `internal/decide`: the platform's action per category. The former tables of `internal/ai`
  (fix templates, platform mitigations, manual categories, the drift resync fix) moved there unchanged (ai keeps
  read-only views); the axes each 1.1 category implies, and the new category names with the 1.1 category each is
  scored as (`runtime_config_value` → `crash_loop_bad_config`, `config_regression` → `bad_deployment`,
  `load_imbalance` → `hotspot`, `db_internal` → `db_latency`; not offered to the model yet). No behavior change.

- A change the fixer plugin refuses is explained where people look: in PR mode with `reports:` set (optional there),
  an incident that ends report-only after the proposer gets its Markdown report, whose "why report only" section
  gives the incident's end reason (the refusal) instead of the report-only-mode text, and a refused mitigation reads
  "the fixer plugin refused this mitigation, no PR: <reason>" instead of "mitigation gate closed". The incident record
  (outcome note, ledger) carries the refusal reason (now covered by a test).
- gitops rollback of images pinned by digest: a kustomize `images:` entry with only `digest` (no `newTag`) goes back to
  the previous known-good digest (repository history, checked against the platform's record, whose versions are then
  digests); a workload `image:` written `repo@sha256:…` works the same. Helm: a values digest key the environment sets,
  else the tag key, else one key holding the whole reference (`repo@sha256:…` / `repo:tag`). Refused: digest-pinned
  with a tag record (changing the tag would not change the image), a Helm key of the other kind. The plan accepts a
  digest for `from` / `to`. History-derived summaries show `repo@digest` instead of the internal `name|tag|digest`.
- Service RED / consumer alerts hardened from a live check (a demo's background noise fired them): telemetry and
  infrastructure services (collector, flagd, jaeger, prometheus, grafana, opensearch, loki, tempo) are excluded by default
  (one `service!~` regex to edit); `RemedyServiceErrorRatio` needs ≥ 0.2 req/s AND ≥ 10 errors in 5 min; latency,
  traffic-drop and consumer-throughput alerts stay silent until the series is ~75 min old (warm-up) and hold 10 min;
  a traffic drop of more than half of a namespace's services at once (load generator stopped) raises no per-service
  alert. Consumer lag / consumption also from Java Kafka client metrics (`kafka_consumer_records_lag_max`,
  `kafka_consumer_records_consumed_total`, JMX-exporter `kafka_consumer_fetch_manager_metrics_*` names); one of the
  three exporter families must be deployed. Error alerts need server-side error status: a fault answered with success
  codes (gRPC 0, no error spans) does not show. New promtool cases: low-traffic service with background 5xx,
  collector / flagd errors, a fresh system without history, a namespace-wide drop, Java-client-only lag; the lag test
  no longer depends on rule-group alignment (it flaked).
- Detection for systems without an SLO on every service: `deploy/alerts/service-red.yaml` — per-service RED alerts from
  whichever OpenTelemetry semconv family exists (span metrics `traces_span_metrics_*`, `http_server_request_duration_seconds_*`,
  `rpc_server_duration_milliseconds_*`): error ratio > 5 %, p95 > 2× its median of the hour before, requests below
  20 % of usual or gone (traffic disappeared); `deploy/alerts/consumer-lag.yaml` — a Kafka consumer group whose lag keeps
  growing or whose consumption stopped (kafka-exporter or OTel kafkametrics names). Intake preset `service-red` maps
  them (new kinds `traffic-drop`, `consumer-lag`, service-level for the cascade hold). promtool tests include steady
  services that raise nothing; the zoo applies the rules and the preset. AIOpsLab TEST: 11 of 12 astronomy fault
  families raised no incident.
- `ai.runs_dir`: every AI diagnosis run (turns: the model's replies, the queries with their results, the claims with the
  platform's re-check) is also written as `<dir>/<symptom id>-<time>.json`, so a miss can be traced. The zoo config sets
  it; replay copies the runs next to each fixture's remedy.log in the results.
- `eval/ollama-model.py` caps one answer at `OLLAMA_NUM_PREDICT` tokens (default 2048; 0 = no cap) and logs
  `truncated` when Ollama stops on the cap. Without it a model that loops generated until the context was full (11k–26k
  tokens, 5–10 minutes per call), blocking the GPU for everyone. Over 1312 recorded zoo calls the median answer was
  147 tokens, p99 1249. No repeat penalty (not shown to leave normal answers unchanged).
- Resync removes fields set out of band explicitly: a server-side-apply sync (Argo CD / Flux) keeps fields another
  manager owns, so re-applying left an undeclared nodeSelector in place. kube_state records the drifted object's
  undeclared fields (`remedy_k8s_drift_undeclared`); a resync of that object gets `fields.remove`, and the gitops plugin
  then also marks the object for a replacing sync (`REMEDY_GITOPS_REPLACE_ANNOTATION`, default Argo CD's
  `argocd.argoproj.io/sync-options: Replace=true`). Verification checks those fields are gone from the live object
  (re-read through kube_state); the alert gone with the fields still there is mitigated, not resolved; when they are
  gone `outcome.verified` includes `k8s_state`. AIOpsLab feedback (assign_node re-run).
- Continuous admission (design §6.18): a pass's diagnoses are no longer one batch. Workers pull from a root-first
  queue that a re-scan of the alerts rebuilds every `diagnosis.rescan` (default 20s) while diagnoses run: a root
  candidate that fires mid-pass goes ahead of every symptom incident not yet started and holds those of its namespace
  and window; in-flight diagnoses are not cancelled. `diagnosis.pass_max` (30m) is a hard bound on a pass's
  diagnoses (bounds `remedy once`): no admission after it, and diagnoses still running are cancelled and retried on
  the next pass. Between passes `serve` re-scans every `rescan` too and starts the next pass at once when an
  alert has no open incident. ITBench feedback (s20: the root's not-ready alert waited 16 minutes behind a pass).
- `deploy/alerts/kube-job-failures-repeated.yaml`: alert KubeJobFailuresRepeated — 3 or more distinct Jobs of one owner
  (a CronJob, or any controller that re-creates Jobs) failed within 15 minutes. KubeJobFailed (`for: 1m`) never fires
  when each failed Job is replaced within a minute. The kube-prometheus intake preset maps it to the owner (kind
  job-failed); the zoo applies it. promtool unit test in `deploy/alerts/tests` (`run.sh`, promtool or docker).
  heldout-v2 (DEV) feedback.
- gitops `set-resources`: `limits.ephemeral-storage` / `requests.ephemeral-storage` (4Mi … 1Ti), also in the AI
  template. The one-step growth bound is max(10 × the current value, a floor of 100m CPU / 128Mi memory / 1Gi
  ephemeral storage), so a starved limit (5m CPU → 90m) can be fixed; the absolute ceilings stay. heldout-v2 (DEV)
  feedback.
- Traces as evidence (design §6.21, `traces:` in remedy.yaml, off by default): a read-only Jaeger or Tempo source.
  The AI may query and claim `traces:<service>:p50|p95|p99|error_ratio|calls` and one hop
  `traces:<caller>-><callee>:…`; claims are re-checked by running the same expression at the same time, like PromQL.
  The document `traces` lists the hops of the symptom service's failing requests (errors, or the slowest 10%).
  AIOpsLab feedback (network_delay / network_loss: no per-service latency metrics).
- An out-of-band change is not a bad deployment (`ai.ReconcileDrift`, rule and AI diagnoses alike): a
  `bad_deployment` conclusion about a workload the drift check found changed out of band shortly before becomes
  `config_drift` with the resync of that workload and no git rollback mitigation (the change did not come through the
  pipeline; rolling back git changes nothing). A bad deploy that is in git stays `bad_deployment`. The drift finding
  already reaches the AI through `k8s_state`. AIOpsLab feedback.
- Drift: scheduling fields on a workload's pod template that the repository does not declare at all (nodeSelector,
  affinity, tolerations) are drift whoever wrote them — also when an out-of-band writer shares the deployer's field
  manager; a declared nodeSelector is compared by value. The tolerations the cluster defaults (not-ready /
  unreachable, NoExecute) are not drift. Value first: a declared field equal to the repository is never drift
  whoever wrote it (an applier switch, CSA → SSA, moves ownership only); managers only matter for undeclared fields.
  `kube_state.appliers` defaults to GitOps controllers only (Argo CD, Flux) — no longer kubectl client-side apply or
  the helm CLI, which is how humans change things out of band; a warning is logged when no write in a namespace comes
  from a configured applier. The zoo names its applier. AIOpsLab feedback (assign_to_non_existent_node).
- Rule causes are expanded: a rule's `cause` template ($name, $label_…) went into diagnoses, reports and PR bodies
  verbatim (seen on drift-resync: "$label_remedy_k8s_drift_kind/$label_remedy_k8s_drift_name …"). It is now rendered
  with the rule's other templates and linted like them; a test fails on any unexpanded `$label_` / `$name` / `${` in a
  diagnosis, report or PR title / body of any shipped rule case. kube_state adds `remedy_k8s_drift_diffs` (what differs on
  the one drifted object). AIOpsLab feedback.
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
