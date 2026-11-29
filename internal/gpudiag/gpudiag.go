// Package gpudiag implements deterministic production GPU and LLM-engine
// diagnosis rules (vLLM PagedAttention KV-cache saturation, NVIDIA DCGM clock
// throttling, and XID hardware faults) on top of snapshot.Snapshot.
//
// Architectural note:
//   - Kept in its own package so internal/rules retains its frozen p2-v1 Git
//     tree hash (201576af596e12588aa27aa2e3586dd576af5fd8) for benchmark
//     reproducibility.
//   - Contains zero LLM calls and zero OpenTelemetry attribute/metric literals
//     (per CLAUDE.md rules 1 and 5).
package gpudiag

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/iyedM/kubepilot/internal/snapshot"
)

// NVML / DCGM clock throttle bitmask constants (DCGM_FI_DEV_CLOCK_THROTTLE_REASONS).
// Note: 0x01 (GpuIdle) and 0x02 (ApplicationsClocksSetting) are benign operational
// states and must be masked out to avoid false positives on idle GPUs.
const (
	nvmlThrottleGpuIdle           uint64 = 0x01
	nvmlThrottleAppClocksSetting  uint64 = 0x02
	nvmlThrottleSWPowerCap        uint64 = 0x04
	nvmlThrottleHWSlowdown        uint64 = 0x08
	nvmlThrottleSyncBoost         uint64 = 0x10
	nvmlThrottleSWThermalSlowdown uint64 = 0x20
	nvmlThrottleHWThermalSlowdown uint64 = 0x40
	nvmlThrottleHWPowerBrake      uint64 = 0x80

	benignThrottleMask = nvmlThrottleGpuIdle | nvmlThrottleAppClocksSetting
)

// AugmentReport evaluates deterministic vLLM & NVIDIA DCGM rules against snap
// and merges any findings into base (sorted by descending confidence, capped at
// Top-3). When snap contains no vLLM or DCGM telemetry, base is returned unchanged.
func AugmentReport(snap *snapshot.Snapshot, base snapshot.Report) snapshot.Report {
	if snap == nil || len(snap.Metrics) == 0 {
		return base
	}

	var extra []snapshot.Finding
	if f := evalVLLMKVCacheSaturation(snap); f != nil {
		extra = append(extra, *f)
	}
	if f := evalGPUThrottlingOrXID(snap); f != nil {
		extra = append(extra, *f)
	}
	if len(extra) == 0 {
		return base
	}

	merged := make([]snapshot.Finding, 0, len(base.TopCauses)+len(extra))
	// If base only had unknown_no_infrastructure_cause because the v1 CPU/K8s
	// rules found no pod/CFS fault, supersede it once concrete GPU/vLLM infra
	// evidence is proven.
	for _, existing := range base.TopCauses {
		if existing.Cause == snapshot.CauseUnknownNoInfra {
			continue
		}
		merged = append(merged, existing)
	}
	merged = append(merged, extra...)

	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].Confidence > merged[j].Confidence
	})
	if len(merged) > 3 {
		merged = merged[:3]
	}

	out := base
	out.Status = snapshot.StatusDiagnosed
	out.Reason = ""
	out.TopCauses = merged
	return out
}

func evalVLLMKVCacheSaturation(snap *snapshot.Snapshot) *snapshot.Finding {
	cacheSeries, ok := snap.Metrics["vllm_gpu_cache_usage_perc"]
	if !ok || len(cacheSeries.Streams) == 0 {
		return nil
	}

	targetNS := inferTargetNamespace(snap)
	var (
		bestRatio float64
		bestTS    time.Time
		bestPod   string
		bestNode  string
	)

	for _, st := range cacheSeries.Streams {
		ns := streamNamespace(st.Labels)
		if ns != "" && ns != targetNS {
			continue
		}
		pod := streamPod(st.Labels)
		for _, smp := range st.Samples {
			if !snap.Window.InWindowWithSkew(smp.Timestamp) {
				continue
			}
			r := normalizeRatio(smp.Value)
			if r > bestRatio {
				bestRatio = r
				bestTS = smp.Timestamp
				bestPod = pod
				bestNode = st.Labels["node"]
			}
		}
	}

	if bestRatio < 0.90 {
		return nil
	}

	maxWaiting, waitTS := maxMetricInWindow(snap, "vllm_num_requests_waiting", targetNS, bestPod)
	preemptDelta, preemptTS := counterDeltaInWindow(snap, "vllm_num_preemptions_total", targetNS, bestPod)
	medTTFTMs, medTPOTMs, traceTS := medianStreamingDecomposition(snap)
	latRatio, p50IncMs, p50BaseMs, reqTS := requestLatencyEscalation(snap)

	corroborated := maxWaiting >= 1.0 || preemptDelta >= 1.0 || medTTFTMs >= 1500.0 || latRatio >= 2.0
	if !corroborated {
		return nil
	}

	comp := resolveWorkloadComponent(snap, targetNS, bestPod, bestNode)
	var evidence []snapshot.EvidenceItem
	evidence = append(evidence, snapshot.EvidenceItem{
		Source:    snapshot.EvidencePrometheus,
		Timestamp: bestTS,
		Summary:   fmt.Sprintf("vllm:gpu_cache_usage_perc peaked at %.1f%% (>= 90%% PagedAttention KV-cache saturation threshold) on pod %s", bestRatio*100.0, nonEmpty(comp.Pod, "model-server")),
	})
	if maxWaiting >= 1.0 {
		evidence = append(evidence, snapshot.EvidenceItem{
			Source:    snapshot.EvidencePrometheus,
			Timestamp: waitTS,
			Summary:   fmt.Sprintf("vllm:num_requests_waiting reached %.0f queued inference requests blocked on KV blocks", maxWaiting),
		})
	}
	if preemptDelta >= 1.0 {
		evidence = append(evidence, snapshot.EvidenceItem{
			Source:    snapshot.EvidencePrometheus,
			Timestamp: preemptTS,
			Summary:   fmt.Sprintf("vllm:num_preemptions_total increased by +%.0f sequence evictions/recomputations during window", preemptDelta),
		})
	}
	if medTTFTMs > 0 {
		if medTPOTMs > 0 {
			evidence = append(evidence, snapshot.EvidenceItem{
				Source:    snapshot.EvidenceTrace,
				Timestamp: traceTS,
				Summary:   fmt.Sprintf("OTel streaming span decomposition isolated bottleneck to prefill/queue wait: median TTFT = %.1f ms vs decode TPOT = %.1f ms/token", medTTFTMs, medTPOTMs),
			})
		} else {
			evidence = append(evidence, snapshot.EvidenceItem{
				Source:    snapshot.EvidenceTrace,
				Timestamp: traceTS,
				Summary:   fmt.Sprintf("OTel trace median Time-To-First-Token (TTFT) spiked to %.1f ms", medTTFTMs),
			})
		}
	} else if latRatio >= 1.5 {
		evidence = append(evidence, snapshot.EvidenceItem{
			Source:    snapshot.EvidenceRequestLog,
			Timestamp: reqTS,
			Summary:   fmt.Sprintf("request p50 latency increased to %.1f ms vs %.1f ms baseline (x%.2f)", p50IncMs, p50BaseMs, latRatio),
		})
	}

	conf := 0.89
	if bestRatio >= 0.95 && (preemptDelta >= 1.0 || maxWaiting >= 2.0) {
		conf = 0.94
	}

	return &snapshot.Finding{
		Rule:       "vllm-kv-cache-saturation",
		Cause:      snapshot.CauseVLLMKVCacheSaturation,
		Confidence: conf,
		Component:  comp,
		Summary: fmt.Sprintf(
			"Pod %s (%s) saturated its vLLM GPU KV-cache (%.1f%%), queuing %.0f requests and triggering %.0f sequence preemptions",
			nonEmpty(comp.Pod, "model-server"), nonEmpty(comp.Workload, "deployment/model-server"),
			bestRatio*100.0, maxWaiting, preemptDelta,
		),
		Evidence: evidence,
	}
}

func evalGPUThrottlingOrXID(snap *snapshot.Snapshot) *snapshot.Finding {
	targetNS := inferTargetNamespace(snap)
	targetNodes := collectTargetNodes(snap, targetNS)

	// 1. Check critical NVIDIA XID hardware/driver faults (DCGM_FI_DEV_XID_ERRORS).
	if xidSeries, ok := snap.Metrics["dcgm_xid_errors"]; ok {
		for _, st := range xidSeries.Streams {
			if !matchesTargetNamespaceOrNode(st.Labels, targetNS, targetNodes) {
				continue
			}
			for _, smp := range st.Samples {
				if !snap.Window.InWindowWithSkew(smp.Timestamp) || smp.Value <= 0 {
					continue
				}
				xidCode := int(smp.Value)
				pod := streamPod(st.Labels)
				node := nonEmpty(st.Labels["Hostname"], st.Labels["node"])
				gpuUUID := nonEmpty(st.Labels["UUID"], st.Labels["gpu"])
				comp := resolveWorkloadComponent(snap, targetNS, pod, node)
				if comp.Node == "" {
					comp.Node = node
				}
				desc := describeXID(xidCode)
				evidence := []snapshot.EvidenceItem{
					{
						Source:    snapshot.EvidencePrometheus,
						Timestamp: smp.Timestamp,
						Summary:   fmt.Sprintf("DCGM_FI_DEV_XID_ERRORS = %d (%s) on GPU %s (node %s)", xidCode, desc, nonEmpty(gpuUUID, "0"), nonEmpty(comp.Node, "gpu-worker")),
					},
				}
				if errRate, errTS := requestErrorFraction(snap); errRate > 0 {
					evidence = append(evidence, snapshot.EvidenceItem{
						Source:    snapshot.EvidenceRequestLog,
						Timestamp: errTS,
						Summary:   fmt.Sprintf("%.0f%% of client inference requests failed during GPU XID fault window", errRate*100.0),
					})
				}
				return &snapshot.Finding{
					Rule:       "gpu-throttling-or-xid",
					Cause:      snapshot.CauseGPUThrottlingOrXID,
					Confidence: 0.95,
					Component:  comp,
					Summary:    fmt.Sprintf("NVIDIA GPU hardware/driver fault XID %d (%s) on node %s impacting %s", xidCode, desc, nonEmpty(comp.Node, "gpu-worker"), nonEmpty(comp.Workload, "deployment/model-server")),
					Evidence:   evidence,
				}
			}
		}
	}

	// 2. Check NVML / DCGM active clock throttling bitmask (excluding 0x1 GpuIdle & 0x2 AppClocks).
	throtSeries, ok := snap.Metrics["dcgm_clock_throttle_reasons"]
	if !ok || len(throtSeries.Streams) == 0 {
		return nil
	}

	var (
		activeMask uint64
		throtTS    time.Time
		throtPod   string
		throtNode  string
		gpuID      string
	)
	for _, st := range throtSeries.Streams {
		if !matchesTargetNamespaceOrNode(st.Labels, targetNS, targetNodes) {
			continue
		}
		for _, smp := range st.Samples {
			if !snap.Window.InWindowWithSkew(smp.Timestamp) || smp.Value <= 0 {
				continue
			}
			rawMask := uint64(smp.Value)
			severeMask := rawMask &^ benignThrottleMask
			if severeMask != 0 && severeMask > activeMask {
				activeMask = severeMask
				throtTS = smp.Timestamp
				throtPod = streamPod(st.Labels)
				throtNode = nonEmpty(st.Labels["Hostname"], st.Labels["node"])
				gpuID = nonEmpty(st.Labels["UUID"], st.Labels["gpu"])
			}
		}
	}
	if activeMask == 0 {
		return nil
	}

	maxTempC, tempTS := maxMetricInWindowAnyNode(snap, "dcgm_gpu_temp", targetNS, targetNodes)
	_, medTPOTMs, traceTS := medianStreamingDecomposition(snap)
	latRatio, p50IncMs, p50BaseMs, reqTS := requestLatencyEscalation(snap)

	// Require corroborating decode/request slowdown or thermal threshold (>= 80C)
	if latRatio < 1.3 && medTPOTMs < 60.0 && maxTempC < 80.0 {
		return nil
	}

	reasons := decodeThrottleReasons(activeMask)
	comp := resolveWorkloadComponent(snap, targetNS, throtPod, throtNode)
	if comp.Node == "" {
		comp.Node = throtNode
	}

	evidence := []snapshot.EvidenceItem{
		{
			Source:    snapshot.EvidencePrometheus,
			Timestamp: throtTS,
			Summary:   fmt.Sprintf("DCGM_FI_DEV_CLOCK_THROTTLE_REASONS bitmask=0x%x (%s) on GPU %s (node %s)", activeMask, strings.Join(reasons, ", "), nonEmpty(gpuID, "0"), nonEmpty(comp.Node, "gpu-worker")),
		},
	}
	if maxTempC > 0 {
		evidence = append(evidence, snapshot.EvidenceItem{
			Source:    snapshot.EvidencePrometheus,
			Timestamp: tempTS,
			Summary:   fmt.Sprintf("DCGM_FI_DEV_GPU_TEMP reached %.1f °C on node %s", maxTempC, nonEmpty(comp.Node, "gpu-worker")),
		})
	}
	if medTPOTMs > 0 {
		evidence = append(evidence, snapshot.EvidenceItem{
			Source:    snapshot.EvidenceTrace,
			Timestamp: traceTS,
			Summary:   fmt.Sprintf("OTel streaming decode latency degraded to median TPOT = %.1f ms/token", medTPOTMs),
		})
	} else if latRatio >= 1.3 {
		evidence = append(evidence, snapshot.EvidenceItem{
			Source:    snapshot.EvidenceRequestLog,
			Timestamp: reqTS,
			Summary:   fmt.Sprintf("request p50 latency increased to %.1f ms vs %.1f ms baseline (x%.2f)", p50IncMs, p50BaseMs, latRatio),
		})
	}

	return &snapshot.Finding{
		Rule:       "gpu-throttling-or-xid",
		Cause:      snapshot.CauseGPUThrottlingOrXID,
		Confidence: 0.91,
		Component:  comp,
		Summary:    fmt.Sprintf("GPU clock throttling (%s) on node %s degraded %s token decode throughput", strings.Join(reasons, "+"), nonEmpty(comp.Node, "gpu-worker"), nonEmpty(comp.Workload, "deployment/model-server")),
		Evidence:   evidence,
	}
}

// --- Pure helpers ------------------------------------------------------------

func inferTargetNamespace(snap *snapshot.Snapshot) string {
	for _, tr := range snap.Traces {
		if tr.ClientNamespace != "" && tr.ClientNamespace != "noise" {
			return tr.ClientNamespace
		}
	}
	for _, p := range snap.Pods {
		if p.Namespace != "" && p.Namespace != "noise" && p.Namespace != "kube-system" && p.Namespace != "observability" {
			return p.Namespace
		}
	}
	return "genai"
}

func collectTargetNodes(snap *snapshot.Snapshot, targetNS string) map[string]bool {
	nodes := make(map[string]bool)
	for _, p := range snap.Pods {
		if p.Namespace == targetNS && p.NodeName != "" {
			nodes[p.NodeName] = true
		}
	}
	return nodes
}

func matchesTargetNamespaceOrNode(labels map[string]string, targetNS string, targetNodes map[string]bool) bool {
	ns := streamNamespace(labels)
	if ns != "" {
		return ns == targetNS
	}
	node := nonEmpty(labels["Hostname"], labels["node"])
	if node != "" && len(targetNodes) > 0 {
		return targetNodes[node]
	}
	return true
}

func streamNamespace(labels map[string]string) string {
	for _, k := range []string{"namespace", "exported_namespace", "kubernetes_namespace", "pod_namespace"} {
		if v := labels[k]; v != "" {
			return v
		}
	}
	return ""
}

func streamPod(labels map[string]string) string {
	for _, k := range []string{"pod", "exported_pod", "kubernetes_pod_name", "pod_name"} {
		if v := labels[k]; v != "" {
			return v
		}
	}
	return ""
}

func normalizeRatio(v float64) float64 {
	if v > 1.0 && v <= 100.0 {
		return v / 100.0
	}
	return v
}

func maxMetricInWindow(snap *snapshot.Snapshot, key, targetNS, preferPod string) (float64, time.Time) {
	s, ok := snap.Metrics[key]
	if !ok {
		return 0, time.Time{}
	}
	var best float64
	var bestTS time.Time
	for _, st := range s.Streams {
		ns := streamNamespace(st.Labels)
		if ns != "" && ns != targetNS {
			continue
		}
		pod := streamPod(st.Labels)
		if preferPod != "" && pod != "" && pod != preferPod {
			continue
		}
		for _, smp := range st.Samples {
			if snap.Window.InWindowWithSkew(smp.Timestamp) && smp.Value > best {
				best = smp.Value
				bestTS = smp.Timestamp
			}
		}
	}
	return best, bestTS
}

func maxMetricInWindowAnyNode(snap *snapshot.Snapshot, key, targetNS string, targetNodes map[string]bool) (float64, time.Time) {
	s, ok := snap.Metrics[key]
	if !ok {
		return 0, time.Time{}
	}
	var best float64
	var bestTS time.Time
	for _, st := range s.Streams {
		if !matchesTargetNamespaceOrNode(st.Labels, targetNS, targetNodes) {
			continue
		}
		for _, smp := range st.Samples {
			if snap.Window.InWindowWithSkew(smp.Timestamp) && smp.Value > best {
				best = smp.Value
				bestTS = smp.Timestamp
			}
		}
	}
	return best, bestTS
}

func counterDeltaInWindow(snap *snapshot.Snapshot, key, targetNS, preferPod string) (float64, time.Time) {
	s, ok := snap.Metrics[key]
	if !ok {
		return 0, time.Time{}
	}
	var bestDelta float64
	var bestTS time.Time
	for _, st := range s.Streams {
		ns := streamNamespace(st.Labels)
		if ns != "" && ns != targetNS {
			continue
		}
		pod := streamPod(st.Labels)
		if preferPod != "" && pod != "" && pod != preferPod {
			continue
		}
		var firstVal, lastVal float64
		var lastTS time.Time
		seen := false
		for _, smp := range st.Samples {
			if !snap.Window.InWindowWithSkew(smp.Timestamp) {
				continue
			}
			if !seen {
				firstVal = smp.Value
				seen = true
			}
			if smp.Value >= lastVal {
				lastVal = smp.Value
				lastTS = smp.Timestamp
			}
		}
		if seen && lastVal-firstVal > bestDelta {
			bestDelta = lastVal - firstVal
			bestTS = lastTS
		}
	}
	return bestDelta, bestTS
}

func medianStreamingDecomposition(snap *snapshot.Snapshot) (medTTFT, medTPOT float64, ts time.Time) {
	var ttfts, tpots []float64
	for _, tr := range snap.Traces {
		if !snap.Window.InWindowWithSkew(tr.StartTime) {
			continue
		}
		if tr.TimeToFirstTokenMs > 0 {
			ttfts = append(ttfts, tr.TimeToFirstTokenMs)
			ts = tr.EndTime
		}
		if tr.TimePerOutputTokenMs > 0 {
			tpots = append(tpots, tr.TimePerOutputTokenMs)
			if ts.IsZero() {
				ts = tr.EndTime
			}
		}
	}
	return medianFloat(ttfts), medianFloat(tpots), ts
}

func requestLatencyEscalation(snap *snapshot.Snapshot) (ratio, p50Inc, p50Base float64, ts time.Time) {
	var baseVals, incVals []float64
	for _, r := range snap.Requests {
		if snap.Window.InBaseline(r.Timestamp) && r.Status >= 200 && r.Status < 400 {
			baseVals = append(baseVals, r.ClientLatencyMs)
		} else if snap.Window.InAnalysisWindow(r.Timestamp) && r.ClientLatencyMs > 0 {
			incVals = append(incVals, r.ClientLatencyMs)
			ts = r.Timestamp
		}
	}
	p50Inc = medianFloat(incVals)
	p50Base = medianFloat(baseVals)
	if p50Base > 0 && p50Inc > 0 {
		ratio = p50Inc / p50Base
	} else if p50Inc >= 2000 {
		ratio = p50Inc / 500.0
	}
	return ratio, p50Inc, p50Base, ts
}

func requestErrorFraction(snap *snapshot.Snapshot) (float64, time.Time) {
	var total, errs int
	var lastErrTS time.Time
	for _, r := range snap.Requests {
		if !snap.Window.InAnalysisWindow(r.Timestamp) {
			continue
		}
		total++
		if r.Status >= 500 || r.Error != "" {
			errs++
			lastErrTS = r.Timestamp
		}
	}
	if total == 0 {
		return 0, time.Time{}
	}
	return float64(errs) / float64(total), lastErrTS
}

func medianFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]float64, len(vals))
	copy(cp, vals)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2.0
}

func resolveWorkloadComponent(snap *snapshot.Snapshot, targetNS, podName, nodeName string) snapshot.Component {
	for _, p := range snap.Pods {
		if p.Namespace != targetNS {
			continue
		}
		if podName != "" && p.Name == podName {
			return snapshot.Component{
				Namespace: p.Namespace,
				Kind:      "Pod",
				Workload:  nonEmpty(p.Workload, "deployment/model-server"),
				Pod:       p.Name,
				Node:      nonEmpty(p.NodeName, nodeName),
			}
		}
	}
	for _, p := range snap.Pods {
		if p.Namespace == targetNS && strings.Contains(p.Name, "model") {
			return snapshot.Component{
				Namespace: p.Namespace,
				Kind:      "Pod",
				Workload:  nonEmpty(p.Workload, "deployment/model-server"),
				Pod:       p.Name,
				Node:      nonEmpty(p.NodeName, nodeName),
			}
		}
	}
	return snapshot.Component{
		Namespace: targetNS,
		Kind:      "Pod",
		Workload:  "deployment/model-server",
		Pod:       podName,
		Node:      nodeName,
	}
}

func decodeThrottleReasons(mask uint64) []string {
	var out []string
	if mask&nvmlThrottleSWPowerCap != 0 {
		out = append(out, "SW_POWER_CAP")
	}
	if mask&nvmlThrottleHWSlowdown != 0 {
		out = append(out, "HW_SLOWDOWN")
	}
	if mask&nvmlThrottleSyncBoost != 0 {
		out = append(out, "SYNC_BOOST")
	}
	if mask&nvmlThrottleSWThermalSlowdown != 0 {
		out = append(out, "SW_THERMAL_SLOWDOWN")
	}
	if mask&nvmlThrottleHWThermalSlowdown != 0 {
		out = append(out, "HW_THERMAL_SLOWDOWN")
	}
	if mask&nvmlThrottleHWPowerBrake != 0 {
		out = append(out, "HW_POWER_BRAKE")
	}
	if len(out) == 0 {
		out = append(out, fmt.Sprintf("MASK_0x%x", mask))
	}
	return out
}

func describeXID(code int) string {
	switch code {
	case 13:
		return "Graphics Engine Exception"
	case 31:
		return "GPU Memory Page Fault (MMU)"
	case 43:
		return "GPU Stopped Processing"
	case 48:
		return "Double-Bit ECC Memory Error"
	case 63, 64:
		return "ECC Page Retirement / Row-Remap Failure"
	case 74:
		return "NVLink Interconnect Error"
	case 79:
		return "GPU Fallen Off the PCIe Bus"
	case 94:
		return "Contained ECC Memory Error"
	case 95:
		return "Uncontained ECC Memory Error"
	default:
		return "NVIDIA Driver/Hardware Fault"
	}
}

func nonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
