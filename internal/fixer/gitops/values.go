package gitops

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Bounds. A fix outside them is refused: a model-proposed number never reaches a manifest unchecked
// (design §9: every op has a value range).
const (
	MinReplicas = 1
	MaxReplicas = 50

	minMilliCPU = 1
	maxMilliCPU = 64000     // 64 cores
	minMemory   = 4 << 20   // 4Mi
	maxMemory   = 256 << 30 // 256Gi
	maxStorage  = 1 << 40   // 1Ti (ephemeral-storage)
	maxFactor   = 10        // a resource may grow at most 10x over its current value in one fix …

	// … or up to these floors, whichever is larger: a tiny starved limit (5m CPU) can be fixed in one step. The
	// absolute bounds above stay the ceiling.
	floorMilliCPU = 100       // 100m
	floorMemory   = 128 << 20 // 128Mi
	floorStorage  = 1 << 30   // 1Gi
)

// growthOK: a resource may go from cur to next in one fix (≤ max(10 × cur, the floor)).
func growthOK(key string, cur, next int64) bool {
	floor := int64(floorMemory)
	switch {
	case strings.HasSuffix(key, ".cpu"):
		floor = floorMilliCPU
	case strings.HasSuffix(key, ".ephemeral-storage"):
		floor = floorStorage
	}
	return cur <= 0 || next <= max(cur*maxFactor, floor)
}

// resourceNames: the container resources set-resources may change.
var resourceNames = []string{"cpu", "memory", "ephemeral-storage"}

// probe int fields: Fields key → (Kubernetes field, min, max).
var probeInts = []struct {
	field, k8s string
	min, max   int
}{
	{"initial_delay_seconds", "initialDelaySeconds", 0, 600},
	{"period_seconds", "periodSeconds", 1, 300},
	{"timeout_seconds", "timeoutSeconds", 1, 60},
	{"failure_threshold", "failureThreshold", 1, 30},
}

var probeKinds = map[string]string{"liveness": "livenessProbe", "readiness": "readinessProbe", "startup": "startupProbe"}

var resourceKeys = []string{"limits.cpu", "limits.memory", "requests.cpu", "requests.memory",
	"limits.ephemeral-storage", "requests.ephemeral-storage"}

var (
	cpuRe      = regexp.MustCompile(`^([0-9]+)m$|^[0-9]+(\.[0-9]{1,3})?$`)
	memRe      = regexp.MustCompile(`^([0-9]+)(Ki|Mi|Gi|Ti|k|M|G|T)?$`)
	pathRe     = regexp.MustCompile(`^/[A-Za-z0-9._~/%-]{0,200}$`)
	portNameRe = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,13}[a-z0-9])?$`)
	tagRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)              // OCI image tag
	digestRe   = regexp.MustCompile(`^[a-z0-9]+(?:[.+_-][a-z0-9]+)*:[a-fA-F0-9]{32,}$`) // OCI digest (sha256:…)
)

// milliCPU parses a CPU quantity (500m, 1, 0.5) into millicores.
func milliCPU(q string) (int64, error) {
	if !cpuRe.MatchString(q) {
		return 0, fmt.Errorf("CPU 数量 %q 的写法不对(例: 250m、1、1.5)", q)
	}
	if strings.HasSuffix(q, "m") {
		return strconv.ParseInt(strings.TrimSuffix(q, "m"), 10, 64)
	}
	f, err := strconv.ParseFloat(q, 64)
	if err != nil {
		return 0, err
	}
	return int64(math.Round(f * 1000)), nil
}

var memUnits = map[string]int64{"": 1, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40}

// memBytes parses a memory quantity (128Mi, 1Gi) into bytes. Lower-case m (milli) is refused: 128m
// of memory is 0.128 bytes, a classic slip.
func memBytes(q string) (int64, error) {
	m := memRe.FindStringSubmatch(q)
	if m == nil {
		return 0, fmt.Errorf("内存数量 %q 的写法不对(例: 128Mi、1Gi;不接受小写 m)", q)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	return n * memUnits[m[2]], nil
}

// quantity validates a resource value; returns its canonical text and its size (millicores / bytes).
func quantity(key string, v any) (string, int64, error) {
	isCPU := strings.HasSuffix(key, ".cpu")
	var s string
	switch x := v.(type) {
	case string:
		s = strings.TrimSpace(x)
	case float64, int, int64, json.Number:
		if !isCPU {
			return "", 0, fmt.Errorf("%s: 内存要带单位(例: 256Mi),不接受裸数字 %v", key, x)
		}
		f, _ := toFloat(x)
		mc := int64(math.Round(f * 1000))
		if mc%1000 == 0 {
			s = strconv.FormatInt(mc/1000, 10)
		} else {
			s = strconv.FormatInt(mc, 10) + "m"
		}
	default:
		return "", 0, fmt.Errorf("%s: 值要是数量字符串,不是 %T", key, v)
	}
	if isCPU {
		mc, err := milliCPU(s)
		if err != nil {
			return "", 0, fmt.Errorf("%s: %w", key, err)
		}
		if mc < minMilliCPU || mc > maxMilliCPU {
			return "", 0, fmt.Errorf("%s: %s 超出范围(1m … 64)", key, s)
		}
		return s, mc, nil
	}
	b, err := memBytes(s)
	if err != nil {
		return "", 0, fmt.Errorf("%s: %w", key, err)
	}
	if strings.HasSuffix(key, ".ephemeral-storage") {
		if b < minMemory || b > maxStorage {
			return "", 0, fmt.Errorf("%s: %s 超出范围(4Mi … 1Ti)", key, s)
		}
		return s, b, nil
	}
	if b < minMemory || b > maxMemory {
		return "", 0, fmt.Errorf("%s: %s 超出范围(4Mi … 256Gi)", key, s)
	}
	return s, b, nil
}

// size: the size of an existing quantity found in a manifest (0, false when absent or unparsable).
func size(key, q string) (int64, bool) {
	if q == "" {
		return 0, false
	}
	var n int64
	var err error
	if strings.HasSuffix(key, ".cpu") {
		n, err = milliCPU(q)
	} else {
		n, err = memBytes(q)
	}
	return n, err == nil
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

// integer: a whole number within [lo, hi] (JSON numbers arrive as float64; digit strings are accepted).
func integer(name string, v any, lo, hi int) (int, error) {
	f, ok := toFloat(v)
	if !ok || math.IsNaN(f) || f != math.Trunc(f) {
		return 0, fmt.Errorf("%s 要是整数(got %v)", name, v)
	}
	if f < float64(lo) || f > float64(hi) {
		return 0, fmt.Errorf("%s = %v 超出范围 %d … %d", name, v, lo, hi)
	}
	return int(f), nil
}

func fieldString(f map[string]any, key string) (string, bool) {
	v, ok := f[key]
	if !ok || v == nil {
		return "", false
	}
	s, isStr := v.(string)
	if !isStr {
		return fmt.Sprint(v), true
	}
	return strings.TrimSpace(s), true
}
