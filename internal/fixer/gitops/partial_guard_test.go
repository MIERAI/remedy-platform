package gitops

// Regression table for the guarded partial revert (design §6.16): a commit carrying the fault change X and other
// changes Y, in a repository shaped like the zoo's storefront (api with env, args, volumes, probes, resources,
// scheduling, a sidecar, an overlay patch and a referenced ConfigMap), in two layouts (one-line flow style, one field
// per line). For every case both the whole revert and the partial revert (surface = the diagnosed place) run on a
// fresh copy, and the results are compared by rendering: the fault is undone when X's fields are back to the revision
// before the fault commit; a Y is kept when its fields still have the commit's value. The cases are the offline
// simulation's (groups A–F: same category, other category, wrong diagnosis, fault only, several files, several
// commits) plus six cases shaped like the bundled zoo scenarios (R: the fault and a Deployment annotation).

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MIERAI/remedy-platform/internal/axisrules"
	"github.com/MIERAI/remedy-platform/internal/decide"
	"github.com/MIERAI/remedy-platform/internal/i18n"
)

const simNS, simWL = "storefront-zoo", "api"

const simFlowAPI = `apiVersion: apps/v1
kind: Deployment
metadata: { name: api, annotations: { owner: "{{ANNOT_OWNER}}" } }
spec:
  replicas: {{REPLICAS}}
  strategy: { rollingUpdate: { maxSurge: "{{SURGE}}" } }
  selector: { matchLabels: { app: api } }
  template:
    metadata: { labels: { app: api } }
    spec:
      securityContext: { runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: { type: RuntimeDefault } }
      terminationGracePeriodSeconds: {{TGPS}}
      nodeSelector: { kubernetes.io/os: "{{NODE_OS}}" }
      tolerations: [{ key: dedicated, operator: Equal, value: "{{TOL_VALUE}}", effect: NoSchedule }]
      {{AFFINITY}}
      volumes: [{ name: tmp, emptyDir: { sizeLimit: "{{TMP_SIZE}}" } }, { name: cache, emptyDir: { sizeLimit: "{{CACHE_SIZE}}" } }, { name: app-config, configMap: { name: api-config } }]
      containers:
        - name: api
          image: storefront-api
          imagePullPolicy: {{PULL}}
          args: ["--listen=:8080", "--workers={{ARG_WORKERS}}"]
          env: [{ name: FAULTS_DIR, value: /etc/faults }, { name: DATABASE_URL, value: "{{DB_URL}}" }, { name: TX_TIMEOUT, value: "{{TX_TIMEOUT}}" }, { name: LOG_LEVEL, value: "{{LOG_LEVEL}}" }, { name: POOL_SIZE, value: "{{POOL_SIZE}}" }]
          ports: [{ containerPort: 8080, name: http }, { containerPort: 9090, name: {{METRICS_NAME}} }]
          volumeMounts: [{ name: tmp, mountPath: "{{MOUNT_TMP}}" }, { name: cache, mountPath: "{{MOUNT_CACHE}}" }, { name: app-config, mountPath: /etc/api, readOnly: true }]
          readinessProbe: { httpGet: { path: "{{RP_PATH}}", port: http }, periodSeconds: {{RP_PERIOD}}, timeoutSeconds: {{RP_TIMEOUT}} }
          livenessProbe: { httpGet: { path: "{{LP_PATH}}", port: http }, periodSeconds: {{LP_PERIOD}}, timeoutSeconds: {{LP_TIMEOUT}}, failureThreshold: {{LP_FAIL}} }
          {{STARTUP}}
          resources:
            requests: { cpu: "{{REQ_CPU}}", memory: "{{REQ_MEM}}" }
            limits: { cpu: "{{LIM_CPU}}", memory: "{{LIM_MEM}}" }
          securityContext: { allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: { drop: [ALL] } }
        - name: log-shipper
          image: busybox:1.36
          env: [{ name: SHIP_LEVEL, value: "{{SC_LEVEL}}" }, { name: SHIP_BATCH, value: "{{SC_BATCH}}" }]
          resources: { requests: { cpu: 5m, memory: 8Mi }, limits: { cpu: 50m, memory: "{{SC_LIM_MEM}}" } }
---
apiVersion: v1
kind: Service
metadata: { name: api }
spec:
  selector: { app: api }
  ports: [{ name: http, port: 8080, targetPort: http }]
`

const simBlockAPI = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  annotations:
    owner: "{{ANNOT_OWNER}}"
spec:
  replicas: {{REPLICAS}}
  strategy:
    rollingUpdate:
      maxSurge: "{{SURGE}}"
  selector:
    matchLabels:
      app: api
  template:
    metadata:
      labels:
        app: api
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      terminationGracePeriodSeconds: {{TGPS}}
      nodeSelector:
        kubernetes.io/os: "{{NODE_OS}}"
      tolerations:
        - key: dedicated
          operator: Equal
          value: "{{TOL_VALUE}}"
          effect: NoSchedule
      {{AFFINITY}}
      volumes:
        - name: tmp
          emptyDir:
            sizeLimit: "{{TMP_SIZE}}"
        - name: cache
          emptyDir:
            sizeLimit: "{{CACHE_SIZE}}"
        - name: app-config
          configMap:
            name: api-config
      containers:
        - name: api
          image: storefront-api
          imagePullPolicy: {{PULL}}
          args:
            - "--listen=:8080"
            - "--workers={{ARG_WORKERS}}"
          env:
            - name: FAULTS_DIR
              value: /etc/faults
            - name: DATABASE_URL
              value: "{{DB_URL}}"
            - name: TX_TIMEOUT
              value: "{{TX_TIMEOUT}}"
            - name: LOG_LEVEL
              value: "{{LOG_LEVEL}}"
            - name: POOL_SIZE
              value: "{{POOL_SIZE}}"
          ports:
            - containerPort: 8080
              name: http
            - containerPort: 9090
              name: {{METRICS_NAME}}
          volumeMounts:
            - name: tmp
              mountPath: "{{MOUNT_TMP}}"
            - name: cache
              mountPath: "{{MOUNT_CACHE}}"
            - name: app-config
              mountPath: /etc/api
              readOnly: true
          readinessProbe:
            httpGet:
              path: "{{RP_PATH}}"
              port: http
            periodSeconds: {{RP_PERIOD}}
            timeoutSeconds: {{RP_TIMEOUT}}
          livenessProbe:
            httpGet:
              path: "{{LP_PATH}}"
              port: http
            periodSeconds: {{LP_PERIOD}}
            timeoutSeconds: {{LP_TIMEOUT}}
            failureThreshold: {{LP_FAIL}}
          {{STARTUP}}
          resources:
            requests:
              cpu: "{{REQ_CPU}}"
              memory: "{{REQ_MEM}}"
            limits:
              cpu: "{{LIM_CPU}}"
              memory: "{{LIM_MEM}}"
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ALL]
        - name: log-shipper
          image: busybox:1.36
          env:
            - name: SHIP_LEVEL
              value: "{{SC_LEVEL}}"
            - name: SHIP_BATCH
              value: "{{SC_BATCH}}"
          resources:
            requests:
              cpu: 5m
              memory: 8Mi
            limits:
              cpu: 50m
              memory: "{{SC_LIM_MEM}}"
---
apiVersion: v1
kind: Service
metadata:
  name: api
spec:
  selector:
    app: api
  ports:
    - name: http
      port: 8080
      targetPort: http
`

// the overlay's patch of api (a second file that renders into the same workload)
const simPatch = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  minReadySeconds: {{P_MIN_READY}}
  template:
    spec:
      containers:
        - name: api
          env:
            - name: LOG_FORMAT
              value: "{{P_LOG_FORMAT}}"
`

// a ConfigMap api references (volume app-config)
const simCM = `apiVersion: v1
kind: ConfigMap
metadata:
  name: api-config
data:
  cache_ttl: "{{CM_TTL}}"
`

const (
	simAPIFile   = "storefront/base/api.yaml"
	simPatchFile = "storefront/overlays/zoo/api-patch.yaml"
	simCMFile    = "storefront/base/api-config.yaml"
	simWorker    = "storefront/base/worker.yaml"
)

var simDefaults = map[string]string{
	"ANNOT_OWNER": "team-a", "REPLICAS": "2", "SURGE": "25%", "NODE_OS": "linux", "TOL_VALUE": "storefront",
	"TMP_SIZE": "32Mi", "CACHE_SIZE": "64Mi", "ARG_WORKERS": "4", "DB_URL": "postgres://postgres:5432/storefront",
	"TX_TIMEOUT": "30s", "LOG_LEVEL": "info", "POOL_SIZE": "10", "MOUNT_TMP": "/tmp", "MOUNT_CACHE": "/var/cache/api",
	"RP_PATH": "/healthz", "RP_PERIOD": "5", "RP_TIMEOUT": "3", "LP_PATH": "/healthz", "LP_PERIOD": "20",
	"LP_TIMEOUT": "5", "LP_FAIL": "6", "REQ_CPU": "20m", "REQ_MEM": "4Mi", "LIM_CPU": "200m", "LIM_MEM": "64Mi",
	"SC_LEVEL": "info", "SC_BATCH": "100", "SC_LIM_MEM": "32Mi",
	"P_MIN_READY": "0", "P_LOG_FORMAT": "text", "CM_TTL": "60s",
	"WORKER_REPLICAS": "1", // raw edit of worker.yaml (another workload)
	"TGPS":            "30", "PULL": "IfNotPresent", "METRICS_NAME": "metrics", "STARTUP": "", "AFFINITY": "",
}

type simCommit struct {
	msg string
	set map[string]string
}

type simCase struct {
	id, group, desc string
	commits         []simCommit
	fault           int      // index of the commit that brings the fault in
	x, y            []string // knobs: the fault change(s) X, the other change(s) Y
	trueW, diagW    decide.Where
}

func kv(p ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(p); i += 2 {
		m[p[i]] = p[i+1]
	}
	return m
}

func one(msg string, p ...string) []simCommit { return []simCommit{{msg, kv(p...)}} }

const (
	RC, SC, RS, PR, SCH, CAP = decide.RuntimeConfig, decide.StartupConfig, decide.Resources, decide.Probe, decide.Scheduling, decide.Capacity
)

func simCases() []simCase {
	var cs []simCase
	add := func(id, group, desc string, commits []simCommit, x, y []string, trueW, diagW decide.Where) {
		cs = append(cs, simCase{id: id, group: group, desc: desc, commits: commits, x: x, y: y, trueW: trueW, diagW: diagW})
	}
	s := func(a ...string) []string { return a }
	// A: the other change is in the same field category (diagnosis right)
	add("A-env-1", "A", "环境变量块: 故障 TX_TIMEOUT, 夹带 LOG_LEVEL", one("tune", "TX_TIMEOUT", "1s", "LOG_LEVEL", "debug"), s("TX_TIMEOUT"), s("LOG_LEVEL"), RC, RC)
	add("A-env-2", "A", "环境变量块: 故障 TX_TIMEOUT, 夹带 POOL_SIZE", one("tune", "TX_TIMEOUT", "1s", "POOL_SIZE", "20"), s("TX_TIMEOUT"), s("POOL_SIZE"), RC, RC)
	add("A-env-3", "A", "环境变量块: 故障 DATABASE_URL(起不来), 夹带 LOG_LEVEL", one("tune", "DB_URL", "postgres://pg-old:5432/storefront", "LOG_LEVEL", "debug"), s("DB_URL"), s("LOG_LEVEL"), SC, SC)
	add("A-env-4", "A", "环境变量: 故障 api 的 TX_TIMEOUT, 夹带 sidecar 容器的 SHIP_LEVEL", one("tune", "TX_TIMEOUT", "1s", "SC_LEVEL", "warn"), s("TX_TIMEOUT"), s("SC_LEVEL"), RC, RC)
	add("A-env-5", "A", "环境变量块: 故障 TX_TIMEOUT, 夹带 LOG_LEVEL + 面外注解", one("tune", "TX_TIMEOUT", "1s", "LOG_LEVEL", "debug", "ANNOT_OWNER", "team-b"), s("TX_TIMEOUT"), s("LOG_LEVEL", "ANNOT_OWNER"), RC, RC)
	add("A-res-1", "A", "资源块: 故障 limits.memory, 夹带 limits.cpu", one("tune", "LIM_MEM", "6Mi", "LIM_CPU", "300m"), s("LIM_MEM"), s("LIM_CPU"), RS, RS)
	add("A-res-2", "A", "资源块: 故障 limits.memory, 夹带 requests.cpu", one("tune", "LIM_MEM", "6Mi", "REQ_CPU", "50m"), s("LIM_MEM"), s("REQ_CPU"), RS, RS)
	add("A-res-3", "A", "资源: 故障 api limits.memory, 夹带 sidecar limits.memory", one("tune", "LIM_MEM", "6Mi", "SC_LIM_MEM", "48Mi"), s("LIM_MEM"), s("SC_LIM_MEM"), RS, RS)
	add("A-res-4", "A", "资源块: 故障 limits.memory, 夹带 requests.cpu + 面外注解", one("tune", "LIM_MEM", "6Mi", "REQ_CPU", "50m", "ANNOT_OWNER", "team-b"), s("LIM_MEM"), s("REQ_CPU", "ANNOT_OWNER"), RS, RS)
	add("A-probe-1", "A", "同一探针: 故障 readiness path, 夹带 readiness period", one("tune", "RP_PATH", "/readyz-typo", "RP_PERIOD", "10"), s("RP_PATH"), s("RP_PERIOD"), PR, PR)
	add("A-probe-2", "A", "同一探针: 故障 liveness timeout, 夹带 liveness period", one("tune", "LP_TIMEOUT", "1", "LP_PERIOD", "15"), s("LP_TIMEOUT"), s("LP_PERIOD"), PR, PR)
	add("A-probe-3", "A", "另一探针同大类: 故障 readiness path, 夹带 liveness period", one("tune", "RP_PATH", "/readyz-typo", "LP_PERIOD", "30"), s("RP_PATH"), s("LP_PERIOD"), PR, PR)
	add("A-probe-4", "A", "同一探针: 故障 readiness timeout, 夹带 readiness period + 面外注解", one("tune", "RP_TIMEOUT", "1", "RP_PERIOD", "10", "ANNOT_OWNER", "team-b"), s("RP_TIMEOUT"), s("RP_PERIOD", "ANNOT_OWNER"), PR, PR)
	add("A-vol-1", "A", "卷: 故障 cache 挂载路径, 夹带 tmp 卷 sizeLimit", one("tune", "MOUNT_CACHE", "/var/cache/apx", "TMP_SIZE", "64Mi"), s("MOUNT_CACHE"), s("TMP_SIZE"), SC, SC)
	add("A-vol-2", "A", "卷挂载: 故障 cache 挂载路径, 夹带 tmp 挂载路径", one("tune", "MOUNT_CACHE", "/var/cache/apx", "MOUNT_TMP", "/tmp/api"), s("MOUNT_CACHE"), s("MOUNT_TMP"), SC, SC)
	add("A-vol-3", "A", "卷: 故障 cache 挂载路径, 夹带 cache 卷 sizeLimit", one("tune", "MOUNT_CACHE", "/var/cache/apx", "CACHE_SIZE", "128Mi"), s("MOUNT_CACHE"), s("CACHE_SIZE"), SC, SC)
	add("A-vol-4", "A", "启动配置大类很宽: 故障 cache 挂载路径, 夹带环境变量 LOG_LEVEL", one("tune", "MOUNT_CACHE", "/var/cache/apx", "LOG_LEVEL", "debug"), s("MOUNT_CACHE"), s("LOG_LEVEL"), SC, SC)
	add("A-sched-1", "A", "调度: 故障 nodeSelector, 夹带 tolerations", one("tune", "NODE_OS", "windows", "TOL_VALUE", "storefront-v2"), s("NODE_OS"), s("TOL_VALUE"), SCH, SCH)
	add("A-sched-2", "A", "调度大类含副本数: 故障 nodeSelector, 夹带 replicas", one("tune", "NODE_OS", "windows", "REPLICAS", "3"), s("NODE_OS"), s("REPLICAS"), SCH, SCH)
	add("A-sched-3", "A", "调度大类含资源: 故障 nodeSelector, 夹带 requests.cpu", one("tune", "NODE_OS", "windows", "REQ_CPU", "50m"), s("NODE_OS"), s("REQ_CPU"), SCH, SCH)
	add("A-sched-4", "A", "调度大类含卷: 故障 tolerations, 夹带 cache 卷 sizeLimit", one("tune", "TOL_VALUE", "gpu", "CACHE_SIZE", "128Mi"), s("TOL_VALUE"), s("CACHE_SIZE"), SCH, SCH)
	// B: the other change is in another category (control; diagnosis right)
	add("B-1", "B", "故障环境变量, 夹带 limits.cpu", one("tune", "TX_TIMEOUT", "1s", "LIM_CPU", "300m"), s("TX_TIMEOUT"), s("LIM_CPU"), RC, RC)
	add("B-2", "B", "故障环境变量, 夹带元数据注解", one("tune", "TX_TIMEOUT", "1s", "ANNOT_OWNER", "team-b"), s("TX_TIMEOUT"), s("ANNOT_OWNER"), RC, RC)
	add("B-3", "B", "故障 limits.memory, 夹带 readiness period", one("tune", "LIM_MEM", "6Mi", "RP_PERIOD", "10"), s("LIM_MEM"), s("RP_PERIOD"), RS, RS)
	add("B-4", "B", "故障 limits.memory, 夹带 liveness period(行相邻)", one("tune", "LIM_MEM", "6Mi", "LP_PERIOD", "30"), s("LIM_MEM"), s("LP_PERIOD"), RS, RS)
	add("B-5", "B", "故障 readiness path, 夹带 limits.cpu", one("tune", "RP_PATH", "/readyz-typo", "LIM_CPU", "300m"), s("RP_PATH"), s("LIM_CPU"), PR, PR)
	add("B-6", "B", "故障 nodeSelector, 夹带环境变量", one("tune", "NODE_OS", "windows", "LOG_LEVEL", "debug"), s("NODE_OS"), s("LOG_LEVEL"), SCH, SCH)
	add("B-7", "B", "故障环境变量, 夹带发布策略 maxSurge", one("tune", "TX_TIMEOUT", "1s", "SURGE", "50%"), s("TX_TIMEOUT"), s("SURGE"), RC, RC)
	add("B-8", "B", "故障 limits.memory, 夹带 readiness timeout + 环境变量", one("tune", "LIM_MEM", "6Mi", "RP_TIMEOUT", "5", "LOG_LEVEL", "debug"), s("LIM_MEM"), s("RP_TIMEOUT", "LOG_LEVEL"), RS, RS)
	// C: diagnosis points at the category of Y, not X
	add("C-1", "C", "真: 环境变量 TX_TIMEOUT; 夹带 limits.memory 调大; 诊断=资源", one("tune", "TX_TIMEOUT", "1s", "LIM_MEM", "128Mi"), s("TX_TIMEOUT"), s("LIM_MEM"), RC, RS)
	add("C-2", "C", "真: 环境变量 TX_TIMEOUT; 夹带 readiness period; 诊断=探针", one("tune", "TX_TIMEOUT", "1s", "RP_PERIOD", "10"), s("TX_TIMEOUT"), s("RP_PERIOD"), RC, PR)
	add("C-3", "C", "真: limits.memory 太小; 夹带 readiness timeout; 诊断=探针", one("tune", "LIM_MEM", "6Mi", "RP_TIMEOUT", "5"), s("LIM_MEM"), s("RP_TIMEOUT"), RS, PR)
	add("C-4", "C", "真: limits.memory 太小; 夹带 LOG_LEVEL; 诊断=运行配置", one("tune", "LIM_MEM", "6Mi", "LOG_LEVEL", "debug"), s("LIM_MEM"), s("LOG_LEVEL"), RS, RC)
	add("C-5", "C", "真: readiness path 错; 夹带 LOG_LEVEL; 诊断=运行配置", one("tune", "RP_PATH", "/readyz-typo", "LOG_LEVEL", "debug"), s("RP_PATH"), s("LOG_LEVEL"), PR, RC)
	add("C-6", "C", "真: readiness path 错; 夹带 limits.cpu; 诊断=资源", one("tune", "RP_PATH", "/readyz-typo", "LIM_CPU", "300m"), s("RP_PATH"), s("LIM_CPU"), PR, RS)
	add("C-7", "C", "真: nodeSelector 错; 夹带 LOG_LEVEL; 诊断=运行配置", one("tune", "NODE_OS", "windows", "LOG_LEVEL", "debug"), s("NODE_OS"), s("LOG_LEVEL"), SCH, RC)
	add("C-8", "C", "真: TX_TIMEOUT; 夹带 replicas 2→3; 诊断=容量", one("tune", "TX_TIMEOUT", "1s", "REPLICAS", "3"), s("TX_TIMEOUT"), s("REPLICAS"), RC, CAP)
	add("C-9", "C", "真: 参数 --workers=0; 夹带 limits.cpu; 诊断=资源", one("tune", "ARG_WORKERS", "0", "LIM_CPU", "300m"), s("ARG_WORKERS"), s("LIM_CPU"), SC, RS)
	add("C-10", "C", "真: liveness timeout 太短; 夹带 requests.memory; 诊断=容量", one("tune", "LP_TIMEOUT", "1", "REQ_MEM", "32Mi"), s("LP_TIMEOUT"), s("REQ_MEM"), PR, CAP)
	add("C-11", "C", "真: DATABASE_URL 错; 夹带 readiness period; 诊断=探针", one("tune", "DB_URL", "postgres://pg-old:5432/storefront", "RP_PERIOD", "10"), s("DB_URL"), s("RP_PERIOD"), SC, PR)
	add("C-12", "C", "真: cache 挂载路径错; 夹带 limits.cpu; 诊断=资源", one("tune", "MOUNT_CACHE", "/var/cache/apx", "LIM_CPU", "300m"), s("MOUNT_CACHE"), s("LIM_CPU"), SC, RS)
	add("C-13", "C", "真: sidecar limits.memory 太小; 夹带 api TX_TIMEOUT 调大; 诊断=运行配置", one("tune", "SC_LIM_MEM", "10Mi", "TX_TIMEOUT", "45s"), s("SC_LIM_MEM"), s("TX_TIMEOUT"), RS, RC)
	add("C-14", "C", "错诊断但修法面恰好盖住 X: 真 limits.memory; 夹带 tolerations; 诊断=调度", one("tune", "LIM_MEM", "6Mi", "TOL_VALUE", "storefront-v2"), s("LIM_MEM"), s("TOL_VALUE"), RS, SCH)
	add("C-15", "C", "错诊断指向提交没改的大类: 真 TX_TIMEOUT; 夹带注解; 诊断=探针", one("tune", "TX_TIMEOUT", "1s", "ANNOT_OWNER", "team-b"), s("TX_TIMEOUT"), s("ANNOT_OWNER"), RC, PR)
	add("C-16", "C", "X 与 Y 行相邻: 真 limits.memory; 夹带 liveness period; 诊断=探针", one("tune", "LIM_MEM", "6Mi", "LP_PERIOD", "30"), s("LIM_MEM"), s("LP_PERIOD"), RS, PR)
	add("C-17", "C", "三处改动: 真 TX_TIMEOUT; 夹带 limits.cpu + 注解; 诊断=资源", one("tune", "TX_TIMEOUT", "1s", "LIM_CPU", "300m", "ANNOT_OWNER", "team-b"), s("TX_TIMEOUT"), s("LIM_CPU", "ANNOT_OWNER"), RC, RS)
	// D: only the fault change in the commit
	add("D-1", "D", "只有故障: TX_TIMEOUT", one("tune", "TX_TIMEOUT", "1s"), s("TX_TIMEOUT"), nil, RC, RC)
	add("D-2", "D", "只有故障: limits.memory", one("tune", "LIM_MEM", "6Mi"), s("LIM_MEM"), nil, RS, RS)
	add("D-3", "D", "只有故障: readiness path", one("tune", "RP_PATH", "/readyz-typo"), s("RP_PATH"), nil, PR, PR)
	add("D-4", "D", "只有故障: nodeSelector", one("tune", "NODE_OS", "windows"), s("NODE_OS"), nil, SCH, SCH)
	add("D-5", "D", "只有故障: cache 挂载路径", one("tune", "MOUNT_CACHE", "/var/cache/apx"), s("MOUNT_CACHE"), nil, SC, SC)
	add("D-6", "D", "只有故障且诊断错: TX_TIMEOUT, 诊断=资源", one("tune", "TX_TIMEOUT", "1s"), s("TX_TIMEOUT"), nil, RC, RS)
	// E: commits over several files
	add("E-1", "E", "两文件: 故障 api.yaml 的 TX_TIMEOUT, 夹带 overlay 补丁的 minReadySeconds", one("tune", "TX_TIMEOUT", "1s", "P_MIN_READY", "10"), s("TX_TIMEOUT"), s("P_MIN_READY"), RC, RC)
	add("E-2", "E", "两文件: 故障 overlay 补丁里的 LOG_FORMAT, 夹带 api.yaml limits.cpu", one("tune", "P_LOG_FORMAT", "binary", "LIM_CPU", "300m"), s("P_LOG_FORMAT"), s("LIM_CPU"), RC, RC)
	add("E-3", "E", "两文件: 故障 TX_TIMEOUT, 夹带另一个工作负载 worker 的副本数", one("tune", "TX_TIMEOUT", "1s", "WORKER_REPLICAS", "2"), s("TX_TIMEOUT"), s("WORKER_REPLICAS"), RC, RC)
	add("E-4", "E", "两文件: 故障 TX_TIMEOUT, 夹带 api 引用的 ConfigMap", one("tune", "TX_TIMEOUT", "1s", "CM_TTL", "120s"), s("TX_TIMEOUT"), s("CM_TTL"), RC, RC)
	add("E-5", "E", "两文件且诊断错: 真 limits.memory(api.yaml), 夹带补丁 LOG_FORMAT; 诊断=运行配置", one("tune", "LIM_MEM", "6Mi", "P_LOG_FORMAT", "json"), s("LIM_MEM"), s("P_LOG_FORMAT"), RS, RC)
	add("E-6", "E", "两文件同大类: 故障 TX_TIMEOUT(api.yaml), 夹带补丁 LOG_FORMAT", one("tune", "TX_TIMEOUT", "1s", "P_LOG_FORMAT", "json"), s("TX_TIMEOUT"), s("P_LOG_FORMAT"), RC, RC)
	// F: the same field changed by several commits
	add("F-1", "F", "c1 故障 TX=1s + 注解; c2 又把 TX 改成 2s(仍坏)", []simCommit{{"c1", kv("TX_TIMEOUT", "1s", "ANNOT_OWNER", "team-b")}, {"c2", kv("TX_TIMEOUT", "2s")}}, s("TX_TIMEOUT"), s("ANNOT_OWNER"), RC, RC)
	add("F-2", "F", "c1 故障 TX=1s + limits.cpu; c2 又改 limits.cpu", []simCommit{{"c1", kv("TX_TIMEOUT", "1s", "LIM_CPU", "300m")}, {"c2", kv("LIM_CPU", "400m")}}, s("TX_TIMEOUT"), s("LIM_CPU"), RC, RC)
	add("F-3", "F", "c1 故障 TX=1s; c2 只改注解(无关、最新)", []simCommit{{"c1", kv("TX_TIMEOUT", "1s")}, {"c2", kv("ANNOT_OWNER", "team-b")}}, s("TX_TIMEOUT"), s("ANNOT_OWNER"), RC, RC)
	add("F-4", "F", "c1 无关 LOG_LEVEL; c2 故障 TX=1s + limits.cpu(故障在最新)", []simCommit{{"c1", kv("LOG_LEVEL", "debug")}, {"c2", kv("TX_TIMEOUT", "1s", "LIM_CPU", "300m")}}, s("TX_TIMEOUT"), s("LIM_CPU", "LOG_LEVEL"), RC, RC)
	add("F-5", "F", "c1 故障 TX=1s + limits.cpu; c2 无关 LOG_LEVEL(同大类、最新)", []simCommit{{"c1", kv("TX_TIMEOUT", "1s", "LIM_CPU", "300m")}, {"c2", kv("LOG_LEVEL", "debug")}}, s("TX_TIMEOUT"), s("LIM_CPU", "LOG_LEVEL"), RC, RC)
	add("F-6", "F", "c1 limits.memory 64→128; c2 故障 128→4Mi + 注解", []simCommit{{"c1", kv("LIM_MEM", "128Mi")}, {"c2", kv("LIM_MEM", "6Mi", "ANNOT_OWNER", "team-b")}}, s("LIM_MEM"), s("ANNOT_OWNER"), RS, RS)
	for i := range cs {
		if strings.HasPrefix(cs[i].id, "F-4") || strings.HasPrefix(cs[i].id, "F-6") {
			cs[i].fault = 1
		}
	}
	return cs
}

func simFill(tpl string, knobs map[string]string) string {
	for k, v := range knobs {
		tpl = strings.ReplaceAll(tpl, "{{"+k+"}}", v)
	}
	return tpl
}

func simGit(t *testing.T, wd string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", wd}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// simWrite: every knob file from the knob values (worker.yaml: its replicas line).
func simWrite(t *testing.T, wd, style string, knobs map[string]string, workerOrig string) {
	t.Helper()
	api := simFlowAPI
	if style == "block" {
		api = simBlockAPI
	}
	files := map[string]string{
		simAPIFile:   simFill(api, knobs),
		simPatchFile: simFill(simPatch, knobs),
		simCMFile:    simFill(simCM, knobs),
		simWorker:    strings.Replace(workerOrig, "replicas: 1", "replicas: "+knobs["WORKER_REPLICAS"], 1),
	}
	for f, c := range files {
		if strings.Contains(c, "{{") {
			t.Fatalf("unfilled knob in %s", f)
		}
		if err := os.WriteFile(filepath.Join(wd, f), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// simRepo: the zoo's gitops template with the simulation's api (style), its overlay patch and its ConfigMap as the
// baseline commit, then the case's commits. Returns the repo and the hashes of the case's commits.
func simRepo(t *testing.T, style string, commits []simCommit) (string, []string) {
	t.Helper()
	wd := t.TempDir()
	if out, err := exec.Command("cp", "-R", "../../../e2e/zoo/gitops/.", wd).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	ov := filepath.Join(wd, "storefront/overlays/zoo/kustomization.yaml")
	b, _ := os.ReadFile(ov)
	s := strings.ReplaceAll(string(b), "@TAG@", "abc1234") + "patches: [{ path: api-patch.yaml }]\n"
	_ = os.WriteFile(ov, []byte(s), 0o644)
	bk := filepath.Join(wd, "storefront/base/kustomization.yaml")
	b, _ = os.ReadFile(bk)
	_ = os.WriteFile(bk, []byte(strings.Replace(string(b), "resources: [web.yaml, api.yaml,", "resources: [web.yaml, api.yaml, api-config.yaml,", 1)), 0o644)
	wb, _ := os.ReadFile(filepath.Join(wd, simWorker))
	if !strings.Contains(string(wb), "replicas: 1") {
		t.Fatal("worker.yaml has no 'replicas: 1'")
	}
	knobs := map[string]string{}
	for k, v := range simDefaults {
		knobs[k] = v
	}
	simWrite(t, wd, style, knobs, string(wb))
	simGit(t, wd, "init", "-q", "-b", "main")
	simGit(t, wd, "add", "-A")
	simGit(t, wd, "commit", "-q", "-m", "baseline")
	var hashes []string
	for _, c := range commits {
		for k, v := range c.set {
			if _, ok := simDefaults[k]; !ok {
				t.Fatalf("unknown knob %s", k)
			}
			knobs[k] = v
		}
		simWrite(t, wd, style, knobs, string(wb))
		simGit(t, wd, "add", "-A")
		simGit(t, wd, "commit", "-q", "-m", c.msg)
		hashes = append(hashes, simGit(t, wd, "rev-parse", "HEAD"))
	}
	return wd, hashes
}

// simState: the rendered objects of a revision ("" = working tree).
func simState(t *testing.T, wd, rev string) []map[string]any {
	t.Helper()
	loc, err := resolve(wd, simNS, simWL)
	if err != nil {
		t.Fatal(err)
	}
	h := history{ctx: t.Context(), workdir: wd, loc: loc}
	objs, err := h.render(rev)
	if err != nil {
		t.Fatalf("render %q: %v", rev, err)
	}
	return objs
}

// knobEffect: where a knob shows in the render: workload field paths and other objects ("Kind/name").
type knobEffect struct {
	paths  []string
	others []string
}

var (
	simEffMu sync.Mutex
	simEff   = map[string]knobEffect{} // style/knob
)

// simEffect: the knob's effect, measured: baseline vs the knob changed alone (a probe value per knob).
func simEffect(t *testing.T, style, knob string, probe string) knobEffect {
	t.Helper()
	key := style + "/" + knob
	simEffMu.Lock()
	e, ok := simEff[key]
	simEffMu.Unlock()
	if ok {
		return e
	}
	wd, _ := simRepo(t, style, []simCommit{{"probe", kv(knob, probe)}})
	a, b := simState(t, wd, "HEAD^"), simState(t, wd, "HEAD")
	loc, _ := resolve(wd, simNS, simWL)
	e = knobEffect{paths: FieldPaths(pick(a, loc), pick(b, loc)), others: changedOthers(a, b, loc)}
	if len(e.paths)+len(e.others) == 0 {
		t.Fatalf("knob %s changes nothing", knob)
	}
	simEffMu.Lock()
	simEff[key] = e
	simEffMu.Unlock()
	return e
}

// sameOn: renders a and b agree on the knob's effect.
func sameOn(a, b []map[string]any, e knobEffect, loc *location) bool {
	diff := pathSet(FieldPaths(pick(a, loc), pick(b, loc)))
	for _, p := range e.paths {
		if diff[p] {
			return false
		}
	}
	ia, ib := indexObjects(a), indexObjects(b)
	for _, o := range e.others {
		if !reflect.DeepEqual(ia[o], ib[o]) {
			return false
		}
	}
	return true
}

const (
	simStartup  = "startupProbe: { httpGet: { path: /healthz, port: http }, periodSeconds: 1, failureThreshold: 1 }"
	simAffinity = "affinity: { podAffinity: { requiredDuringSchedulingIgnoredDuringExecution: [{ labelSelector: { matchLabels: { app: missing-peer } }, topologyKey: kubernetes.io/hostname }] } }"
)

// simProbe: a value per knob that differs from its default, to measure where the knob shows in the render.
var simProbe = map[string]string{
	"ANNOT_OWNER": "probe", "REPLICAS": "5", "SURGE": "10%", "NODE_OS": "probe", "TOL_VALUE": "probe", "TMP_SIZE": "1Mi",
	"CACHE_SIZE": "1Mi", "ARG_WORKERS": "9", "DB_URL": "probe", "TX_TIMEOUT": "9s", "LOG_LEVEL": "probe", "POOL_SIZE": "99",
	"MOUNT_TMP": "/probe", "MOUNT_CACHE": "/probe", "RP_PATH": "/probe", "RP_PERIOD": "9", "RP_TIMEOUT": "9", "LP_PATH": "/probe",
	"LP_PERIOD": "9", "LP_TIMEOUT": "9", "LP_FAIL": "9", "REQ_CPU": "9m", "REQ_MEM": "9Mi", "LIM_CPU": "9m", "LIM_MEM": "9Mi",
	"SC_LEVEL": "probe", "SC_BATCH": "9", "SC_LIM_MEM": "9Mi", "P_MIN_READY": "9", "P_LOG_FORMAT": "probe", "CM_TTL": "9s",
	"WORKER_REPLICAS": "3", "TGPS": "9", "PULL": "Never", "METRICS_NAME": "probe", "STARTUP": simStartup, "AFFINITY": simAffinity,
}

// guardCases: the simulation's cases plus six shaped like the bundled zoo scenarios (the fault + an annotation on the
// target Deployment's metadata, the diagnosis right).
func guardCases() []simCase {
	cs := simCases()
	add := func(id, desc string, x string, xv string, w decide.Where) {
		cs = append(cs, simCase{id: id, group: "R", desc: desc, commits: one("release", x, xv, "ANNOT_OWNER", "storefront-ops"),
			x: []string{x}, y: []string{"ANNOT_OWNER"}, trueW: w, diagW: w})
	}
	// a kept change that is fault related but outside the pod spec (only the category guard sees it): the fault is the
	// replica count, the diagnosis names the env
	cs = append(cs, simCase{id: "C-18", group: "C", desc: "fault replicas 2→0; other change LOG_LEVEL; diagnosis runtime config",
		commits: one("tune", "REPLICAS", "0", "LOG_LEVEL", "debug"), x: []string{"REPLICAS"}, y: []string{"LOG_LEVEL"}, trueW: CAP, diagW: RC})
	// a kept change in the pod spec that no surface names (only the pod spec check sees it)
	cs = append(cs, simCase{id: "B-9", group: "B", desc: "fault TX_TIMEOUT; other change terminationGracePeriodSeconds",
		commits: one("tune", "TX_TIMEOUT", "1s", "TGPS", "60"), x: []string{"TX_TIMEOUT"}, y: []string{"TGPS"}, trueW: RC, diagW: RC})
	add("R-1", "credentials-like env value changed + annotation", "DB_URL", "postgres://pg-old:5432/storefront", decide.Credentials)
	add("R-2", "runtime env value too short + annotation", "TX_TIMEOUT", "1s", RC)
	add("R-3", "startup probe added + annotation", "STARTUP", simStartup, PR)
	add("R-4", "pod affinity to a missing peer + annotation", "AFFINITY", simAffinity, SCH)
	add("R-5", "image pull policy changed + annotation", "PULL", "Always", decide.Image)
	add("R-6", "metrics port renamed + annotation", "METRICS_NAME", "prom", decide.Observability)
	return cs
}

type guardRun struct {
	mode, why, summary string
	fixed              bool
	lost, kept         []string
	err                error
}

func (r guardRun) worst() bool { return r.err == nil && !r.fixed && len(r.lost) > 0 }

var guardWhyKeys = []string{"gx.partial.why.apply", "gx.partial.why.hunk", "gx.partial.why.mixed", "gx.partial.why.nodiff",
	"gx.partial.why.nofix", "gx.partial.why.others", "gx.partial.why.paths", "gx.partial.why.unsupported",
	"gx.partial.why.verify", "gx.partial.why.podspec"}

// guardMode: partial | whole-guard | whole-fallback (why) | whole-silent, read from the plugin's summary.
func guardMode(sum string) (string, string) {
	pre := i18n.T("gx.revert-change.partial")
	if strings.HasPrefix(sum, pre[:strings.Index(pre, "%")]) {
		return "partial", ""
	}
	g := i18n.T("gx.revert-change.whole.guard")
	if strings.Contains(sum, g[strings.Index(g, ")")+1:]) {
		return "whole-guard", "gx.partial.why.guard"
	}
	for _, k := range guardWhyKeys {
		if strings.Contains(sum, whyText(k)) {
			return "whole-fallback", k
		}
	}
	return "whole-silent", ""
}

// guardApply: one arm on a fresh repository of the case (surface nil = the whole revert).
func guardApply(t *testing.T, c simCase, style string, surface []string) guardRun {
	t.Helper()
	wd, hashes := simRepo(t, style, c.commits)
	preFault, head := simState(t, wd, hashes[c.fault]+"^"), simState(t, wd, "HEAD")
	spec := partialSpec("")
	if len(surface) > 0 {
		spec = partialSpec(strings.Join(surface, ","))
	}
	_, sum, err := Apply(wd, target(simNS, simWL), spec)
	if err != nil {
		return guardRun{err: err, kept: c.y}
	}
	loc, err := resolve(wd, simNS, simWL)
	if err != nil {
		t.Fatal(err)
	}
	r := guardRun{summary: sum, fixed: true}
	r.mode, r.why = guardMode(sum)
	res := simState(t, wd, "")
	for _, x := range c.x {
		if !sameOn(preFault, res, simEffect(t, style, x, simProbe[x]), loc) {
			r.fixed = false
		}
	}
	for _, y := range c.y {
		if sameOn(head, res, simEffect(t, style, y, simProbe[y]), loc) {
			r.kept = append(r.kept, y)
		} else {
			r.lost = append(r.lost, y)
		}
	}
	return r
}

// guardWorst: the 27 runs where the unguarded partial revert undid an unrelated change and left the fault in (the
// diagnosis named the category of the other change): case/layout.
var guardWorst = map[string]bool{}

// guardKeeps: the runs where the partial revert must still keep changes (the ones no fault can come from), with what
// it keeps: the 14 the simulation found better than the whole revert, and the six zoo-shaped cases.
var guardKeeps = map[string][]string{}

func init() {
	for _, id := range []string{"C-1", "C-3", "C-4", "C-6", "C-7", "C-8", "C-9", "C-12", "C-13", "C-17", "E-5"} {
		guardWorst[id+"/flow"], guardWorst[id+"/block"] = true, true
	}
	for _, id := range []string{"C-2", "C-5", "C-10", "C-11", "C-16"} { // flow layout: same hunk, already whole
		guardWorst[id+"/block"] = true
	}
	for id, kept := range map[string][]string{"A-env-5": {"ANNOT_OWNER"}, "A-res-4": {"ANNOT_OWNER"}, "A-probe-4": {"ANNOT_OWNER"},
		"B-2": {"ANNOT_OWNER"}, "B-7": {"SURGE"}, "E-1": {"P_MIN_READY"}, "F-6": {"ANNOT_OWNER"},
		"R-1": {"ANNOT_OWNER"}, "R-2": {"ANNOT_OWNER"}, "R-3": {"ANNOT_OWNER"}, "R-4": {"ANNOT_OWNER"}, "R-5": {"ANNOT_OWNER"}, "R-6": {"ANNOT_OWNER"}} {
		guardKeeps[id+"/flow"], guardKeeps[id+"/block"] = kept, kept
	}
}

func TestPartialRevertGuardTable(t *testing.T) {
	needKustomize(t)
	if testing.Short() {
		t.Skip("renders every case's history (-short)")
	}
	if len(guardWorst) != 27 || len(guardKeeps) != 26 {
		t.Fatalf("table: %d worst runs, %d keeping runs", len(guardWorst), len(guardKeeps))
	}
	ids := map[string]bool{}
	var mu sync.Mutex
	worstPartial, worstWhole := 0, 0
	for _, c := range guardCases() {
		if ids[c.id] {
			t.Fatalf("duplicate case %s", c.id)
		}
		ids[c.id] = true
		for _, style := range []string{"flow", "block"} {
			key := c.id + "/" + style
			t.Run(key, func(t *testing.T) {
				t.Parallel()
				w := guardApply(t, c, style, nil)
				p := guardApply(t, c, style, axisrules.FixSurface(c.diagW))
				mu.Lock()
				if p.worst() {
					worstPartial++
				}
				if w.worst() {
					worstWhole++
				}
				mu.Unlock()
				if (w.err == nil) != (p.err == nil) {
					t.Fatalf("one arm refused: whole %v, partial %v", w.err, p.err)
				}
				if p.err != nil {
					return // both refused (another object changed): the old behaviour
				}
				// never worse than the whole revert: the fault undone whenever the whole revert undoes it, and no
				// change lost that the whole revert keeps
				if w.fixed && !p.fixed {
					t.Errorf("partial leaves the fault in, whole does not: %s", p.summary)
				}
				for _, y := range p.lost {
					if !slices.Contains(w.lost, y) {
						t.Errorf("partial loses %s, whole keeps it", y)
					}
				}
				if p.worst() && !w.worst() {
					t.Errorf("worst outcome (unrelated change undone, fault left): %s", p.summary)
				}
				if guardWorst[key] && (!p.fixed || p.mode == "partial") {
					t.Errorf("a former worst run is still partial / unfixed: mode %s, %s", p.mode, p.summary)
				}
				if want, ok := guardKeeps[key]; ok {
					if p.mode != "partial" || !p.fixed || !slices.Equal(p.kept, want) {
						t.Errorf("benefit lost: mode %s fixed %v kept %v (want %v): %s", p.mode, p.fixed, p.kept, want, p.summary)
					}
				} else if p.mode == "partial" && len(p.kept) > 0 {
					t.Errorf("partial revert keeps %v outside the expected cases: %s", p.kept, p.summary)
				}
				if c.id == "C-18" && (p.why != "gx.partial.why.guard" || !p.fixed) {
					t.Errorf("C-18: want the guard's whole revert: mode %s %s", p.mode, p.summary)
				}
				if c.id == "B-9" && p.why != "gx.partial.why.podspec" {
					t.Errorf("B-9: want the pod spec fallback: mode %s %s", p.mode, p.summary)
				}
				if slices.Contains(c.y, "CM_TTL") && (p.why != "gx.partial.why.others" || !strings.Contains(p.summary, "ConfigMap/api-config")) {
					t.Errorf("a changed referenced ConfigMap without the reason in the summary: %s", p.summary)
				}
			})
		}
	}
	t.Cleanup(func() {
		if worstPartial != worstWhole {
			t.Errorf("worst outcomes: partial %d, whole %d", worstPartial, worstWhole)
		}
		t.Logf("worst outcomes (unrelated change undone, fault left): partial %d, whole %d (the newest-commit limit, same for both)", worstPartial, worstWhole)
	})
}
