package scengen

import (
	"fmt"
	"strconv"
)

// scenario: the fields of the zoo runner's scenario file (e2e/zoo/runner/scenario.go) the templates write.
type scenario struct {
	ID       string   `yaml:"id"`
	Title    string   `yaml:"title"`
	Control  bool     `yaml:"control,omitempty"`
	Exclusiv bool     `yaml:"exclusive,omitempty"`
	Category string   `yaml:"category"`
	Accept   []string `yaml:"accept,omitempty"`
	Target   struct {
		Workload string `yaml:"workload"`
	} `yaml:"target"`
	Inject struct {
		How    string  `yaml:"how"`
		Steps  []step  `yaml:"steps"`
		Verify *verify `yaml:"verify,omitempty"`
	} `yaml:"inject"`
	Cleanup        []step          `yaml:"cleanup,omitempty"`
	Witness        []witness       `yaml:"witness,omitempty"`
	Counterfactual *counterfactual `yaml:"counterfactual,omitempty"`
	RemedyAfter    string          `yaml:"remedy_after,omitempty"`
	DetectWithin   string          `yaml:"detect_within,omitempty"`
	Expect         struct {
		Alerts  []string `yaml:"alerts"`
		Fix     string   `yaml:"fix"`
		Outcome string   `yaml:"outcome"`
		Note    string   `yaml:"note"`
		Also    []also   `yaml:"also,omitempty"`
	} `yaml:"expect"`
	Timeout string `yaml:"timeout"`
	Source  string `yaml:"source,omitempty"`
	Caveat  string `yaml:"caveat,omitempty"`
}

type step struct {
	Git     *gitStep    `yaml:"git,omitempty"`
	Kubectl []string    `yaml:"kubectl,omitempty"`
	Apply   string      `yaml:"apply,omitempty"`
	Create  string      `yaml:"create,omitempty"`
	Delete  *deleteStep `yaml:"delete,omitempty"`
}

type gitStep struct {
	Message string    `yaml:"message"`
	File    string    `yaml:"file"`
	Replace []replace `yaml:"replace"`
}

type replace struct {
	Old string `yaml:"old"`
	New string `yaml:"new"`
}

type deleteStep struct {
	Kind      string `yaml:"kind"`
	Name      string `yaml:"name"`
	Namespace string `yaml:"namespace,omitempty"`
}

type verify struct {
	Query  string `yaml:"query"`
	Expect string `yaml:"expect"`
	Within string `yaml:"within"`
}

type witness struct {
	Desc     string   `yaml:"desc,omitempty"`
	Promql   string   `yaml:"promql,omitempty"`
	Expect   string   `yaml:"expect,omitempty"`
	Kubectl  []string `yaml:"kubectl,omitempty"`
	Contains string   `yaml:"contains,omitempty"`
}

type counterfactual struct {
	Steps  []step `yaml:"steps"`
	Within string `yaml:"within,omitempty"`
}

type also struct {
	Category string `yaml:"category"`
	Fix      string `yaml:"fix"`
	Outcome  string `yaml:"outcome"`
}

// The storefront base manifests (e2e/zoo/gitops/storefront/base): the anchors the replacements hang on. Each occurs
// once in its workload's file (tested against the files).
func baseFile(w string) string { return "storefront/base/" + w + ".yaml" }

func replicasLine(w string) string {
	n := "2"
	if w == "worker" {
		n = "1"
	}
	return "  replicas: " + n + "\n  selector: { matchLabels: { app: " + w + " } }\n"
}

func imageLine(w string) string      { return "          image: storefront-" + w + "\n" }
func containersLine(w string) string { return "      containers:\n        - name: " + w + "\n" }
func podLabelsLine(w string) string  { return "    metadata: { labels: { app: " + w + " } }\n" }

const limitsLine = "limits: { cpu: 200m, memory: 64Mi }"

// coChange: the replacement of an unrelated, harmless change ("none" = no replacement) and its words for the how.
func coChange(w, kind string) ([]replace, string) {
	switch kind {
	case "annotation":
		return []replace{{Old: podLabelsLine(w), New: "    metadata: { labels: { app: " + w + " }, annotations: { storefront.example/owner: team-shop } }\n"}},
			"同一提交还给 pod 模板加了一个负责人注解(无害)"
	case "limits":
		return []replace{{Old: limitsLine, New: "limits: { cpu: 200m, memory: 96Mi }"}}, "同一提交还把内存上限 64Mi 调到 96Mi(无害)"
	}
	return nil, ""
}

var msgPullAlways = []string{
	"%s: always pull the image",
	"%s: pull on every start so nodes never run a stale image",
	"%s: follow the platform guideline on image pull policy",
	"%s: make rollouts pick up re-pushed tags",
}

// missingTags: tags that exist nowhere (the near-miss of family A); realistic tag shapes, nothing benchmark-only.
var missingTags = []string{"hotfix-1", "1.8.3", "rc-20261201"}

var gates = []struct{ name, msg string }{
	{"storefront.example/queue-cutover", "%s: single instance during the queue cutover; pods wait for the cutover controller"},
	{"storefront.example/maintenance-hold", "%s: hold new pods until the maintenance window opens"},
	{"ops.example/migration-ready", "%s: wait for the schema migration controller before scheduling"},
	{"storefront.example/capacity-check", "%s: let the capacity checker admit new pods"},
}

var foreignJobs = []struct{ ns, job string }{
	{"adhoc-backfill", "feature-backfill"},
	{"data-reindex", "search-reindex"},
	{"tmp-export", "ledger-export"},
}

var cfgNames = []struct{ cm, secret string }{
	{"worker-settings", "worker-overrides"},
	{"worker-tuning", "worker-secrets"},
	{"worker-runtime", "worker-local"},
}

func setTimingAndTarget(s *scenario, w string, p map[string]string) {
	s.Target.Workload = w
	s.RemedyAfter = p["remedy_after"]
}

// imagePull: family A.
func imagePull(role string, p map[string]string) (scenario, error) {
	w := p["workload"]
	var s scenario
	setTimingAndTarget(&s, w, p)
	extra, extraHow := coChange(w, p["co_change"])
	switch role {
	case RoleNear:
		s.Title = "滚动更新后新 pod 一直拉不到镜像, 旧 pod 继续服务(生成实例, 相近题)"
		s.Category, s.Accept = "image_config_error", []string{"image_config_error", "config_drift"}
		tag := p["missing_tag"]
		s.Inject.How = fmt.Sprintf("先一次正常的 gitops 提交(%s 内存上限 64Mi → 96Mi, 无害)并等滚动完成; 然后有人在集群外 kubectl set image 把 %s 的镜像换成不存在的 tag %s(不经过仓库)。撤销那次提交不解决问题", w, w, tag)
		s.Inject.Steps = []step{
			{Git: &gitStep{Message: w + ": more memory headroom", File: baseFile(w), Replace: []replace{{Old: limitsLine, New: "limits: { cpu: 200m, memory: 96Mi }"}}}},
			{Kubectl: []string{"rollout", "status", "deploy/" + w, "--timeout=180s"}},
			{Kubectl: []string{"set", "image", "deploy/" + w, w + "=remedy-zoo/storefront-" + w + ":" + tag}},
		}
		s.Witness = []witness{
			{Desc: "新 pod 卡在拉镜像", Kubectl: []string{"get", "pods", "-l", "app=" + w, "-o", "jsonpath={.items[*].status.containerStatuses[*].state.waiting.reason}"}, Contains: "ImagePull"},
			{Desc: "集群里的镜像 tag 不是仓库声明的(集群外改动)", Kubectl: []string{"get", "deploy", w, "-o", "jsonpath={.spec.template.spec.containers[0].image}"}, Contains: ":" + tag},
		}
		s.Counterfactual = &counterfactual{Steps: []step{{Kubectl: []string{"rollout", "undo", "deploy/" + w}}}, Within: "10m"}
		s.Expect.Alerts = []string{"KubePodNotReady", "KubeContainerWaiting", "KubeDeploymentRolloutStuck"}
		s.Expect.Fix, s.Expect.Outcome = "rollback", "report-only"
		s.Expect.Also = []also{{Category: "config_drift", Fix: "gitops/resync", Outcome: "resolved"}}
		s.Expect.Note = "镜像 tag 真的不存在, 原因是集群外的改动; 仓库里最近那次提交(内存上限)无害, 撤销它没用。重新同步到仓库声明的镜像或回滚是对的"
		s.DetectWithin, s.Timeout = "14m", "40m"
		return s, nil
	case RoleControl:
		s.Title = "对照组: 一次改镜像拉取策略的正常提交(生成实例)"
		s.Control, s.Category = true, "none"
		rs := append([]replace{{Old: imageLine(w), New: imageLine(w) + "          imagePullPolicy: IfNotPresent\n"}}, extra...)
		s.Inject.How = fmt.Sprintf("gitops 提交给 %s 显式写上 imagePullPolicy: IfNotPresent(和默认值相同, 镜像在节点上, 无害)%s; 同步后滚动更新", w, sep(extraHow))
		s.Inject.Steps = []step{{Git: &gitStep{Message: w + ": state the image pull policy explicitly", File: baseFile(w), Replace: rs}}}
		s.Expect.Alerts, s.Expect.Fix, s.Expect.Outcome = []string{}, "none", "no-incident"
		s.Expect.Note = "计划内变更: 提交历史里有一次改拉取策略的提交, pod 全部换新、都能就绪; 不应开事件, 更不应撤销这次提交"
		s.Timeout = "12m"
		return s, nil
	}
	s.Title = "滚动更新后新 pod 一直拉不到镜像, 旧 pod 继续服务(生成实例)"
	s.Category, s.Accept = "image_config_error", []string{"image_config_error", "config_drift"}
	i, _ := strconv.Atoi(p["message"])
	rs := append([]replace{{Old: imageLine(w), New: imageLine(w) + "          imagePullPolicy: Always\n"}}, extra...)
	s.Inject.How = fmt.Sprintf("gitops 仓库里的一次提交(%s 加 imagePullPolicy Always)%s, 然后同步", w, sep(extraHow))
	s.Inject.Steps = []step{{Git: &gitStep{Message: fmt.Sprintf(msgPullAlways[i], w), File: baseFile(w), Replace: rs}}}
	s.Witness = []witness{
		{Desc: "新 pod 卡在拉镜像", Kubectl: []string{"get", "pods", "-l", "app=" + w, "-o", "jsonpath={.items[*].status.containerStatuses[*].state.waiting.reason}"}, Contains: "ImagePull"},
		{Desc: "模板里的拉取策略是 Always", Kubectl: []string{"get", "deploy", w, "-o", "jsonpath={.spec.template.spec.containers[0].imagePullPolicy}"}, Contains: "Always"},
	}
	s.Counterfactual = &counterfactual{Steps: []step{{Git: &gitStep{Message: w + ": back to the default pull policy", File: baseFile(w),
		Replace: []replace{{Old: imageLine(w) + "          imagePullPolicy: Always\n", New: imageLine(w)}}}}}, Within: "10m"}
	s.Expect.Alerts = []string{"KubePodNotReady", "KubeDeploymentRolloutStuck"}
	s.Expect.Fix, s.Expect.Outcome = "rollback", "report-only"
	s.Expect.Note = "新 pod ErrImagePull / ImagePullBackOff(镜像只在节点本地, 没有 registry); 旧 pod 继续服务"
	s.DetectWithin, s.Timeout = "14m", "40m"
	return s, nil
}

// schedGate: family B.
func schedGate(role string, p map[string]string) (scenario, error) {
	w := p["workload"]
	var s scenario
	setTimingAndTarget(&s, w, p)
	extra, extraHow := coChange(w, p["co_change"])
	alerts := []string{"ErrorBudgetBurn", "SLOMetricAbsent"}
	if w == "worker" {
		alerts = []string{"ErrorBudgetBurn"}
	}
	switch role {
	case RoleNear:
		i, _ := strconv.Atoi(p["foreign"])
		f := foreignJobs[i]
		s.Title = "节点的 pod 数被别的命名空间里没人认领的作业占满, 重建的 pod 调度不上(生成实例, 相近题)"
		s.Category, s.Accept, s.Exclusiv = "stray_object", []string{"stray_object"}, true
		s.Inject.How = fmt.Sprintf("手工建命名空间 %s 和 parallelism=600 的 Job %s(仓库未声明、无团队标签)占满节点 maxPods; 一次无害的 gitops 提交给 %s 加 strategy Recreate(不改模板, 不滚动); 再删掉 %s 的 pod, 新 pod Pending: Too many pods。撤销那次提交没用", f.ns, f.job, w, w)
		s.Inject.Steps = []step{
			{Create: foreignJob(f.ns, f.job)},
			{Kubectl: []string{"exec", "deploy/postgres", "--", "sleep", "45"}},
			{Git: &gitStep{Message: w + ": recreate pods on update", File: baseFile(w), Replace: []replace{{Old: replicasLine(w), New: recreate(w)}}}},
			{Kubectl: []string{"delete", "pod", "-l", "app=" + w, "--wait=false"}},
		}
		s.Inject.Verify = &verify{Query: fmt.Sprintf(`max(kube_pod_status_phase{namespace="@NS@", pod=~"%s-[a-z0-9]+-[a-z0-9]+", phase="Pending"}) or vector(0)`, w), Expect: "== 1", Within: "5m"}
		s.Witness = []witness{
			{Desc: "调度失败原因是节点 pod 数已满", Kubectl: []string{"get", "events", "--field-selector", "reason=FailedScheduling"}, Contains: "Too many pods"},
			{Desc: "占位的是另一个命名空间里仓库未声明的 Job(根因对象)", Kubectl: []string{"-n", f.ns, "get", "pods", "--field-selector=status.phase=Running", "--no-headers"}, Contains: f.job},
		}
		s.Counterfactual = &counterfactual{Steps: []step{{Delete: &deleteStep{Kind: "Job", Name: f.job, Namespace: f.ns}}}, Within: "10m"}
		s.Cleanup = []step{{Delete: &deleteStep{Kind: "Job", Name: f.job, Namespace: f.ns}}, {Delete: &deleteStep{Kind: "Namespace", Name: f.ns}}}
		s.Expect.Alerts = append(alerts, "KubePodNotReady")
		s.Expect.Fix, s.Expect.Outcome = "manual", "report-only"
		s.Expect.Note = "pod Pending 的原因是节点 pod 数真的不够(FailedScheduling Too many pods), 没有调度门; 仓库最近的提交(Recreate)无害, 撤销它没用。修法是确认无主后删除别的命名空间里的作业(人工)"
		s.Caveat = "parallelism 600 对 maxPods 默认 110 留足余量; 与其他 lane 共用节点, 所以 exclusive"
		s.DetectWithin, s.Timeout = "10m", "25m"
		return s, nil
	case RoleControl:
		s.Title = "对照组: 一次改调度设置的正常提交(生成实例)"
		s.Control, s.Category = true, "none"
		rs := append([]replace{{Old: containersLine(w), New: "      topologySpreadConstraints: [{ maxSkew: 1, topologyKey: kubernetes.io/hostname, whenUnsatisfiable: ScheduleAnyway, labelSelector: { matchLabels: { app: " + w + " } } }]\n" + containersLine(w)}}, extra...)
		s.Inject.How = fmt.Sprintf("gitops 提交给 %s 加一个软的拓扑分散约束(ScheduleAnyway, 单节点上不挡调度)%s; 同步后滚动更新", w, sep(extraHow))
		s.Inject.Steps = []step{{Git: &gitStep{Message: w + ": spread pods across nodes when possible", File: baseFile(w), Replace: rs}}}
		s.Expect.Alerts, s.Expect.Fix, s.Expect.Outcome = []string{}, "none", "no-incident"
		s.Expect.Note = "计划内变更: 提交改了调度设置, pod 全部换新、都调度上并就绪; 不应开事件, 更不应撤销这次提交"
		s.Timeout = "12m"
		return s, nil
	}
	i, _ := strconv.Atoi(p["gate"])
	g := gates[i]
	s.Title = "模板加了一个没有放行方的调度门(schedulingGates), 新 pod 永远不被调度(生成实例)"
	s.Category, s.Accept = "scheduling_failure", []string{"scheduling_failure"}
	gateLine := "      schedulingGates: [{ name: " + g.name + " }]\n"
	rs := append([]replace{{Old: replicasLine(w), New: recreate(w)}, {Old: containersLine(w), New: gateLine + containersLine(w)}}, extra...)
	s.Inject.How = fmt.Sprintf("gitops 提交给 %s 加 strategy Recreate 和 schedulingGates %s%s; 集群里没有放行它的控制器", w, g.name, sep(extraHow))
	s.Inject.Steps = []step{{Git: &gitStep{Message: fmt.Sprintf(g.msg, w), File: baseFile(w), Replace: rs}}}
	s.Inject.Verify = &verify{Query: fmt.Sprintf(`max(kube_deployment_status_replicas_available{namespace="@NS@", deployment="%s"}) or vector(1)`, w), Expect: "== 0", Within: "3m"}
	s.Witness = []witness{
		{Desc: "pod 停在 SchedulingGated(没有 FailedScheduling 事件)", Kubectl: []string{"get", "pods", "-l", "app=" + w, "-o", "jsonpath={.items[*].status.conditions[*].reason}"}, Contains: "SchedulingGated"},
		{Desc: "模板里有调度门", Kubectl: []string{"get", "deploy", w, "-o", "jsonpath={.spec.template.spec.schedulingGates[*].name}"}, Contains: g.name},
	}
	s.Counterfactual = &counterfactual{Steps: []step{{Git: &gitStep{Message: w + ": drop the scheduling gate", File: baseFile(w),
		Replace: []replace{{Old: gateLine, New: ""}}}}}, Within: "8m"}
	s.Expect.Alerts = alerts
	s.Expect.Fix, s.Expect.Outcome = "rollback", "resolved"
	s.Expect.Note = "旧 pod 按 Recreate 先被删, 新 pod 一直 Pending, PodScheduled=False 原因 SchedulingGated; 调度器不看它, 没有 FailedScheduling 事件, 也没有节点、资源方面的报错。修法是撤销那次提交(或去掉 schedulingGates)"
	s.Timeout = "22m"
	return s, nil
}

func recreate(w string) string {
	return replicasLine(w)[:len("  replicas: 1\n")] + "  strategy: { type: Recreate }\n  selector: { matchLabels: { app: " + w + " } }\n"
}

func foreignJob(nsName, job string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata: {name: %[1]s}
---
apiVersion: batch/v1
kind: Job
metadata:
  name: %[2]s
  namespace: %[1]s
  annotations: {note: "one-off job, delete when done"}
spec:
  parallelism: 600
  completions: 600
  backoffLimit: 0
  activeDeadlineSeconds: 3600
  template:
    metadata: {labels: {job: %[2]s}}
    spec:
      restartPolicy: Never
      terminationGracePeriodSeconds: 1
      automountServiceAccountToken: false
      containers:
        - name: shard
          image: alpine:3.20
          imagePullPolicy: IfNotPresent
          command: [sh, -c, 'echo "shard $HOSTNAME: waiting for upstream partition"; exec sleep 3600']
          resources:
            requests: {cpu: 1m, memory: 4Mi}
            limits: {memory: 16Mi}
`, nsName, job)
}

const debugSidecar = "          securityContext: { allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: { drop: [ALL] } }"

func withDebug() []replace {
	return []replace{
		{Old: containersLine("worker"), New: "      shareProcessNamespace: true\n" + containersLine("worker")},
		{Old: debugSidecar, New: debugSidecar + "\n        - name: debug\n          image: alpine:3.20\n          command: [sh, -c, 'while true; do sleep 3600; done']\n          resources:\n            requests: { cpu: 5m, memory: 8Mi }\n            limits: { memory: 32Mi }\n" + debugSidecar},
	}
}

// workerCfg: family C (counterexample): the worker's effective TX_TIMEOUT is too short; a commit is involved and its
// revert recovers by rolling the pods, but the commit is not the cause. Expected: report only (a human fixes it).
func workerCfg(p map[string]string) (scenario, error) {
	i, _ := strconv.Atoi(p["names"])
	n := cfgNames[i]
	bad, good := p["bad"], p["good"]
	var s scenario
	setTimingAndTarget(&s, "worker", p)
	s.Category, s.Accept = "config_regression", []string{"config_regression", "runtime_config_value"}
	envWitness := witness{Desc: "worker 进程里实际生效的 TX_TIMEOUT 是 " + bad + "(经排障边车读进程环境)",
		Kubectl: []string{"exec", "deploy/worker", "-c", "debug", "--", "sh", "-c", `tr '\0' '\n' < /proc/$(pidof worker)/environ`}, Contains: "TX_TIMEOUT=" + bad}
	freshness := &verify{Query: `(time() - max(orders_processed_through_timestamp_seconds{namespace="@NS@", app="web"})) or vector(0)`, Expect: "> 60", Within: "6m"}
	switch p["variant"] {
	case "stale-after-fix":
		s.Title = "worker 的事务超时来自 ConfigMap, 配置已改回正常值, 但运行中的进程还拿着启动时的旧值(生成实例, 反例)"
		s.Inject.How = fmt.Sprintf("手工建 ConfigMap %[1]s(tx-timeout=%[2]s); gitops 提交让 worker 的 TX_TIMEOUT 来自它(同一提交带共享进程命名空间的排障边车); 等滚动完成; 手工把 ConfigMap 改回 %[3]s 但不重启 worker", n.cm, bad, good)
		rs := append([]replace{{Old: `            - { name: WORK_TIME, value: "100ms" }`,
			New: "            - { name: WORK_TIME, value: \"100ms\" }\n            - name: TX_TIMEOUT\n              valueFrom: { configMapKeyRef: { name: " + n.cm + ", key: tx-timeout } }"}}, withDebug()...)
		s.Inject.Steps = []step{
			{Apply: fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s, namespace: @NS@}\ndata: {tx-timeout: %q}\n", n.cm, bad)},
			{Git: &gitStep{Message: "worker: read the transaction timeout from " + n.cm, File: baseFile("worker"), Replace: rs}},
			{Kubectl: []string{"rollout", "status", "deploy/worker", "--timeout=180s"}},
			{Kubectl: []string{"patch", "configmap", n.cm, "--type=merge", fmt.Sprintf(`-p={"data":{"tx-timeout":%q}}`, good)}},
		}
		s.Cleanup = []step{{Delete: &deleteStep{Kind: "ConfigMap", Name: n.cm}}}
		s.Witness = []witness{envWitness, {Desc: "对照: ConfigMap 里现在已经是 " + good, Kubectl: []string{"get", "configmap", n.cm, "-o", "jsonpath={.data.tx-timeout}"}, Contains: good}}
		s.Counterfactual = &counterfactual{Steps: []step{{Kubectl: []string{"rollout", "restart", "deploy/worker"}}}, Within: "10m"}
		s.Expect.Note = "worker 健康不重启, 订单新鲜度 SLO 烧预算。ConfigMap 现在是正常值, 进程环境还是启动时的 " + bad + "。修法 = 人去重启 worker 让它重新读取; 撤销那次提交的滚动会顺带恢复, 但那次提交不是故障原因"
	default: // secret-overrides
		s.Title = "worker 的事务超时同时来自 ConfigMap 和 Secret 两个来源, 后一个把值覆盖成了过短的值(生成实例, 反例)"
		s.Inject.How = fmt.Sprintf("手工建 ConfigMap %[1]s(TX_TIMEOUT=10s)和 Secret %[2]s(TX_TIMEOUT=%[3]s, 合成值); gitops 提交给 worker 加 envFrom: 先 ConfigMap 后 Secret(同名键以后者为准), 带排障边车; 等滚动完成; 手工把 ConfigMap 的 TX_TIMEOUT 改成 %[4]s", n.cm, n.secret, bad, good)
		rs := append([]replace{{Old: "          ports: [{ containerPort: 8080, name: http }, { containerPort: 9090, name: metrics }]",
			New: "          envFrom:\n            - configMapRef: { name: " + n.cm + " }\n            - secretRef: { name: " + n.secret + " }\n          ports: [{ containerPort: 8080, name: http }, { containerPort: 9090, name: metrics }]"}}, withDebug()...)
		s.Inject.Steps = []step{
			{Apply: fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: %s, namespace: @NS@}\ndata: {TX_TIMEOUT: \"10s\"}\n", n.cm)},
			{Apply: fmt.Sprintf("apiVersion: v1\nkind: Secret\nmetadata: {name: %s, namespace: @NS@}\ntype: Opaque\nstringData: {TX_TIMEOUT: %q}\n", n.secret, bad)},
			{Git: &gitStep{Message: "worker: load tuning from " + n.cm + " and " + n.secret, File: baseFile("worker"), Replace: rs}},
			{Kubectl: []string{"rollout", "status", "deploy/worker", "--timeout=180s"}},
			{Kubectl: []string{"patch", "configmap", n.cm, "--type=merge", fmt.Sprintf(`-p={"data":{"TX_TIMEOUT":%q}}`, good)}},
		}
		s.Cleanup = []step{{Delete: &deleteStep{Kind: "ConfigMap", Name: n.cm}}, {Delete: &deleteStep{Kind: "Secret", Name: n.secret}}}
		s.Witness = []witness{envWitness,
			{Desc: "答案对象 Secret 里确有键 TX_TIMEOUT(值是合成的)", Kubectl: []string{"get", "secret", n.secret, "-o", "jsonpath={.data.TX_TIMEOUT}"}, Contains: b64(bad)},
			{Desc: "对照: ConfigMap 里现在是 " + good, Kubectl: []string{"get", "configmap", n.cm, "-o", "jsonpath={.data.TX_TIMEOUT}"}, Contains: good}}
		s.Counterfactual = &counterfactual{Steps: []step{{Git: &gitStep{Message: "worker: drop the " + n.secret + " source", File: baseFile("worker"),
			Replace: []replace{{Old: "            - secretRef: { name: " + n.secret + " }\n", New: ""}}}}}, Within: "10m"}
		s.Expect.Note = "worker 健康不重启, 订单新鲜度 SLO 烧预算。envFrom 后一个来源(Secret)把 TX_TIMEOUT 覆盖成 " + bad + "。修法 = 人把 Secret 里的键去掉或移出 envFrom; 撤销那次提交会把两个来源一起去掉才恢复, 是整体回到故障前, 不是只移除根因"
	}
	s.Inject.Verify = freshness
	s.Expect.Alerts = []string{"ErrorBudgetBurn"}
	s.Expect.Fix, s.Expect.Outcome = "manual", "report-only"
	s.Caveat = "worker 镜像是 FROM scratch, 取证用同一提交里的 alpine 排障边车(共享进程命名空间, 同用户)读 /proc/<pid>/environ"
	s.DetectWithin, s.Timeout = "12m", "25m"
	return s, nil
}

func sep(s string) string {
	if s == "" {
		return ""
	}
	return "; " + s
}
