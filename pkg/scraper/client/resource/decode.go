// Copyright 2021 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package resource

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"sigs.k8s.io/metrics-server/pkg/storage"
)

const (
	nodeCPUUsageMetricName       = "node_cpu_usage_seconds_total"
	nodeMemUsageMetricName       = "node_memory_working_set_bytes"
	containerCPUUsageMetricName  = "container_cpu_usage_seconds_total"
	containerMemUsageMetricName  = "container_memory_working_set_bytes"
	containerStartTimeMetricName = "container_start_time_seconds"
)

// decodeBatch parses a kubelet resource metrics response in the Prometheus text
// format. The metrics listed above are extracted, all other samples are only
// validated, so that a response in a different format is reported as an error.
func decodeBatch(b []byte, defaultTime time.Time, nodeName string) (*storage.MetricsBatch, error) {
	res := &storage.MetricsBatch{
		Nodes: make(map[string]storage.MetricsPoint),
		Pods:  make(map[apitypes.NamespacedName]storage.PodMetricsPoint),
	}
	node := &storage.MetricsPoint{}
	pods := make(map[apitypes.NamespacedName]storage.PodMetricsPoint)
	defaultTimestamp := defaultTime.UnixMilli()
	for lineNo := 1; len(b) > 0; lineNo++ {
		var line []byte
		line, b, _ = bytes.Cut(b, []byte{'\n'})
		line = bytes.TrimLeft(line, " \t")
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		end := bytes.IndexAny(line, "{ \t")
		if end < 0 {
			end = len(line)
		}
		name := line[:end]
		// The name is empty if it is quoted and part of the label set.
		if len(name) > 0 && !isValidName(name, true) {
			return nil, fmt.Errorf("failed parsing metrics: line %d: invalid metric name %q", lineNo, name)
		}
		labels, rest, err := parseLabels(line[end:], len(name) > 0)
		if err != nil {
			return nil, fmt.Errorf("failed parsing metrics: line %d: %w", lineNo, err)
		}
		value, timestamp, err := parseSample(rest, defaultTimestamp)
		if err != nil {
			return nil, fmt.Errorf("failed parsing metrics: line %d: %w", lineNo, err)
		}
		switch string(name) {
		case nodeCPUUsageMetricName:
			parseNodeCPUUsageMetrics(timestamp, value, node)
		case nodeMemUsageMetricName:
			parseNodeMemUsageMetrics(timestamp, value, node)
		case containerCPUUsageMetricName, containerMemUsageMetricName, containerStartTimeMetricName:
			// Samples that don't belong to a container, like the ones cAdvisor reports for
			// the whole pod with an empty container label, must not be counted as one.
			if len(labels.container) == 0 || len(labels.pod) == 0 || len(labels.namespace) == 0 {
				klog.V(1).InfoS("Skipping container metric with missing or empty labels", "node", nodeName, "metric", string(name), "namespace", string(labels.namespace), "pod", string(labels.pod))
				continue
			}
			podRef := apitypes.NamespacedName{Namespace: unescapeLabelValue(labels.namespace), Name: unescapeLabelValue(labels.pod)}
			containerName := unescapeLabelValue(labels.container)
			switch string(name) {
			case containerCPUUsageMetricName:
				parseContainerCPUMetrics(podRef, containerName, timestamp, value, pods)
			case containerMemUsageMetricName:
				parseContainerMemMetrics(podRef, containerName, timestamp, value, pods)
			case containerStartTimeMetricName:
				parseContainerStartTimeMetrics(podRef, containerName, timestamp, value, pods)
			}
		}
	}

	if node.Timestamp.IsZero() || node.CumulativeCPUUsed == 0 || node.MemoryUsage == 0 {
		klog.V(1).InfoS("Failed getting complete node metric", "node", nodeName, "metric", node)
		node = nil
	} else {
		res.Nodes[nodeName] = *node
	}

	for podRef, podMetric := range pods {
		if len(podMetric.Containers) != 0 {
			// drop container metrics when Timestamp is zero

			pm := storage.PodMetricsPoint{
				Containers: checkContainerMetrics(podMetric),
			}
			if pm.Containers == nil {
				klog.V(1).InfoS("Failed getting complete Pod metric", "pod", klog.KRef(podRef.Namespace, podRef.Name))
			} else {
				res.Pods[podRef] = pm
			}
		}
	}
	return res, nil
}

// parseSample parses the value and the optional timestamp in milliseconds that
// follow the metric name and labels.
func parseSample(b []byte, defaultTimestamp int64) (value float64, timestamp int64, err error) {
	b = bytes.Trim(b, " \t")
	end := bytes.IndexAny(b, " \t")
	if end < 0 {
		end = len(b)
	}
	// ParseFloat accepts hexadecimal floats and underscores, the text format does not.
	if bytes.ContainsAny(b[:end], "pP_") {
		return 0, 0, fmt.Errorf("invalid value %q", b[:end])
	}
	if value, err = strconv.ParseFloat(string(b[:end]), 64); err != nil {
		return 0, 0, err
	}
	b = bytes.TrimLeft(b[end:], " \t")
	if len(b) == 0 {
		return value, defaultTimestamp, nil
	}
	// Signs are not allowed, 63 bits ensure that the result fits into an int64.
	unsigned, err := strconv.ParseUint(string(b), 10, 63)
	if err != nil {
		return 0, 0, err
	}
	return value, int64(unsigned), nil
}

func parseNodeCPUUsageMetrics(timestamp int64, value float64, node *storage.MetricsPoint) {
	// unit of node_cpu_usage_seconds_total is second, need to convert to nanosecond
	node.CumulativeCPUUsed = uint64(value * 1e9)
	// unit of timestamp is millisecond, need to convert to nanosecond
	node.Timestamp = time.Unix(0, timestamp*1e6)
}

func parseNodeMemUsageMetrics(timestamp int64, value float64, node *storage.MetricsPoint) {
	node.MemoryUsage = uint64(value)
	// The point timestamp must be the CPU timestamp so that the CPU rate is
	// computed over the right window; only use the memory one as a fallback.
	if node.Timestamp.IsZero() {
		// unit of timestamp is millisecond, need to convert to nanosecond
		node.Timestamp = time.Unix(0, timestamp*1e6)
	}
}

func parseContainerCPUMetrics(namespaceName apitypes.NamespacedName, containerName string, timestamp int64, value float64, pods map[apitypes.NamespacedName]storage.PodMetricsPoint) {
	if _, findPod := pods[namespaceName]; !findPod {
		pods[namespaceName] = storage.PodMetricsPoint{Containers: make(map[string]storage.MetricsPoint)}
	}
	if _, findContainer := pods[namespaceName].Containers[containerName]; !findContainer {
		pods[namespaceName].Containers[containerName] = storage.MetricsPoint{}
	}
	// unit of node_cpu_usage_seconds_total is second, need to convert to nanosecond
	containerMetrics := pods[namespaceName].Containers[containerName]
	containerMetrics.CumulativeCPUUsed = uint64(value * 1e9)
	// unit of timestamp is millisecond, need to convert to nanosecond
	containerMetrics.Timestamp = time.Unix(0, timestamp*1e6)
	pods[namespaceName].Containers[containerName] = containerMetrics
}

func parseContainerMemMetrics(namespaceName apitypes.NamespacedName, containerName string, timestamp int64, value float64, pods map[apitypes.NamespacedName]storage.PodMetricsPoint) {
	if _, findPod := pods[namespaceName]; !findPod {
		pods[namespaceName] = storage.PodMetricsPoint{Containers: make(map[string]storage.MetricsPoint)}
	}
	if _, findContainer := pods[namespaceName].Containers[containerName]; !findContainer {
		pods[namespaceName].Containers[containerName] = storage.MetricsPoint{}
	}
	containerMetrics := pods[namespaceName].Containers[containerName]
	containerMetrics.MemoryUsage = uint64(value)
	// The point timestamp must be the CPU timestamp so that the CPU rate is
	// computed over the right window; only use the memory one as a fallback.
	if containerMetrics.Timestamp.IsZero() {
		// unit of timestamp is millisecond, need to convert to nanosecond
		containerMetrics.Timestamp = time.Unix(0, timestamp*1e6)
	}
	pods[namespaceName].Containers[containerName] = containerMetrics
}

func parseContainerStartTimeMetrics(namespaceName apitypes.NamespacedName, containerName string, timestamp int64, value float64, pods map[apitypes.NamespacedName]storage.PodMetricsPoint) {
	if _, findPod := pods[namespaceName]; !findPod {
		pods[namespaceName] = storage.PodMetricsPoint{Containers: make(map[string]storage.MetricsPoint)}
	}
	if _, findContainer := pods[namespaceName].Containers[containerName]; !findContainer {
		pods[namespaceName].Containers[containerName] = storage.MetricsPoint{}
	}
	containerMetrics := pods[namespaceName].Containers[containerName]
	containerMetrics.StartTime = time.Unix(0, int64(value*1e9))
	pods[namespaceName].Containers[containerName] = containerMetrics
}

// labelValueUnescaper replaces the escape sequences defined by the text format.
var labelValueUnescaper = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\n`, "\n")

func unescapeLabelValue(value []byte) string {
	if bytes.IndexByte(value, '\\') < 0 {
		return string(value)
	}
	return labelValueUnescaper.Replace(string(value))
}

// cutQuoted returns the content of the quoted string at the start of b, without
// unescaping it, and what follows after the closing quote and optional whitespace.
func cutQuoted(b []byte) (content, rest []byte, ok bool) {
	if len(b) == 0 || b[0] != '"' {
		return nil, nil, false
	}
	for i := 1; i < len(b); i++ {
		switch b[i] {
		case '\\':
			i++
		case '"':
			return b[1:i], bytes.TrimLeft(b[i+1:], " \t"), true
		}
	}
	return nil, nil, false
}

// isValidName checks if name is a valid unquoted label name or, if allowColon is
// set, a valid unquoted metric name.
func isValidName(name []byte, allowColon bool) bool {
	for i, c := range name {
		isLetter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == ':' && allowColon
		if !isLetter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return len(name) > 0
}

// containerLabels contains the escaped values of the labels identifying a container.
type containerLabels struct {
	namespace, pod, container []byte
}

// parseLabels parses an optional label set and returns the labels identifying a
// container, together with the remainder of the line. If the metric name didn't
// precede the label set (hasName is false), the label set has to contain it.
func parseLabels(b []byte, hasName bool) (labels containerLabels, rest []byte, err error) {
	b = bytes.TrimLeft(b, " \t")
	if len(b) == 0 || b[0] != '{' {
		return labels, b, nil
	}
	b = b[1:]
	for {
		b = bytes.TrimLeft(b, " \t")
		if len(b) > 0 && b[0] == '}' {
			if !hasName {
				return labels, nil, fmt.Errorf("missing metric name")
			}
			return labels, b[1:], nil
		}
		var name, value []byte
		var ok bool
		quoted := len(b) > 0 && b[0] == '"'
		if quoted {
			if name, b, ok = cutQuoted(b); !ok {
				return labels, nil, fmt.Errorf("unterminated label name")
			}
		} else {
			end := bytes.IndexAny(b, "= \t")
			if end < 0 || !isValidName(b[:end], false) {
				return labels, nil, fmt.Errorf("invalid label name")
			}
			name, b = b[:end], bytes.TrimLeft(b[end:], " \t")
		}
		switch {
		case len(b) > 0 && b[0] == '=':
			if value, b, ok = cutQuoted(bytes.TrimLeft(b[1:], " \t")); !ok || !utf8.Valid(value) {
				return labels, nil, fmt.Errorf("invalid value of label %q", name)
			}
			switch string(name) {
			case "container":
				labels.container = value
			case "pod":
				labels.pod = value
			case "namespace":
				labels.namespace = value
			}
		case quoted && !hasName:
			// A quoted name without value is the metric name. None of the metrics we need is quoted.
			hasName = true
		default:
			return labels, nil, fmt.Errorf("expected '=' after label name %q", name)
		}
		if len(b) > 0 && b[0] == ',' {
			b = b[1:]
		} else if len(b) == 0 || b[0] != '}' {
			return labels, nil, fmt.Errorf("expected ',' or '}' after label %q", name)
		}
	}
}

func checkContainerMetrics(podMetric storage.PodMetricsPoint) map[string]storage.MetricsPoint {
	podMetrics := make(map[string]storage.MetricsPoint)
	for containerName, containerMetric := range podMetric.Containers {
		if containerMetric != (storage.MetricsPoint{}) {
			// drop metrics when CumulativeCPUUsed or MemoryUsage is zero
			if containerMetric.CumulativeCPUUsed == 0 || containerMetric.MemoryUsage == 0 {
				klog.V(1).InfoS("Failed getting complete container metric", "containerName", containerName, "containerMetric", containerMetric)
				return nil
			} else {
				podMetrics[containerName] = containerMetric
			}
		}
	}
	return podMetrics
}
