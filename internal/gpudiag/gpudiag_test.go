package gpudiag

import (
	"strings"
	"testing"
	"time"

	"github.com/iyedM/kubepilot/internal/snapshot"
)

func baseGPUWindow() (time.Time, snapshot.Window) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	return t0, snapshot.Window{
		From:          t0,
		To:            t0.Add(3 * time.Minute),
		Baseline:      &snapshot.TimeRange{From: t0.Add(-3 * time.Minute), To: t0, Reason: "baseline"},
		SkewTolerance: 30 * time.Second,
	}
}

func TestVLLMKVCacheSaturationAndTTFTDecomposition(t *testing.T) {
	t0, win := baseGPUWindow()
	snap := &snapshot.Snapshot{
		Window: win,
		Pods: []snapshot.PodSnapshot{
			{
				Name:      "vllm-qwen-7b-6f9b8",
				Namespace: "genai",
				Workload:  "deployment/vllm-qwen-7b",
				NodeName:  "gpu-worker-a100-1",
				Phase:     "Running",
			},
		},
		Traces: []snapshot.TraceSummary{
			{
				TraceID:              "tr-kv-1",
				StartTime:            t0.Add(30 * time.Second),
				EndTime:              t0.Add(36 * time.Second),
				InferenceMs:          5400,
				TimeToFirstTokenMs:   4800,
				TimePerOutputTokenMs: 24,
				ClientNamespace:      "genai",
			},
		},
		Metrics: map[string]snapshot.Series{
			"vllm_gpu_cache_usage_perc": {
				Streams: []snapshot.MetricStream{{
					Labels: map[string]string{"namespace": "genai", "pod": "vllm-qwen-7b-6f9b8"},
					Samples: []snapshot.MetricSample{
						{Timestamp: t0.Add(20 * time.Second), Value: 0.965},
					},
				}},
			},
			"vllm_num_requests_waiting": {
				Streams: []snapshot.MetricStream{{
					Labels: map[string]string{"namespace": "genai", "pod": "vllm-qwen-7b-6f9b8"},
					Samples: []snapshot.MetricSample{
						{Timestamp: t0.Add(25 * time.Second), Value: 7},
					},
				}},
			},
			"vllm_num_preemptions_total": {
				Streams: []snapshot.MetricStream{{
					Labels: map[string]string{"namespace": "genai", "pod": "vllm-qwen-7b-6f9b8"},
					Samples: []snapshot.MetricSample{
						{Timestamp: t0.Add(5 * time.Second), Value: 10},
						{Timestamp: t0.Add(45 * time.Second), Value: 22},
					},
				}},
			},
		},
	}

	base := snapshot.Report{Status: snapshot.StatusUnknown, Window: win}
	rep := AugmentReport(snap, base)
	if rep.Status != snapshot.StatusDiagnosed || len(rep.TopCauses) != 1 {
		t.Fatalf("expected StatusDiagnosed with 1 cause, got %+v", rep)
	}
	top := rep.TopCauses[0]
	if top.Cause != snapshot.CauseVLLMKVCacheSaturation || top.Confidence < 0.90 {
		t.Fatalf("unexpected top cause: %+v", top)
	}
	foundTTFT := false
	for _, ev := range top.Evidence {
		if strings.Contains(ev.Summary, "TTFT = 4800.0 ms") && strings.Contains(ev.Summary, "TPOT = 24.0 ms/token") {
			foundTTFT = true
		}
	}
	if !foundTTFT {
		t.Fatalf("expected TTFT vs TPOT evidence item, got: %+v", top.Evidence)
	}
}

func TestGPUIdleBitmaskIgnoredAndThermalThrottleDetected(t *testing.T) {
	t0, win := baseGPUWindow()

	// 1. Benign GpuIdle (0x1) + AppClocks (0x2) = 0x3 must NOT fire false positives
	idleSnap := &snapshot.Snapshot{
		Window: win,
		Pods: []snapshot.PodSnapshot{
			{Name: "model-server-gpu", Namespace: "genai", Workload: "deployment/model-server", NodeName: "gpu-node-1"},
		},
		Metrics: map[string]snapshot.Series{
			"dcgm_clock_throttle_reasons": {
				Streams: []snapshot.MetricStream{{
					Labels:  map[string]string{"Hostname": "gpu-node-1", "gpu": "0"},
					Samples: []snapshot.MetricSample{{Timestamp: t0.Add(20 * time.Second), Value: 3}},
				}},
			},
		},
	}
	idleRep := AugmentReport(idleSnap, snapshot.Report{Status: snapshot.StatusUnknown, Window: win})
	if idleRep.Status != snapshot.StatusUnknown || len(idleRep.TopCauses) != 0 {
		t.Fatalf("expected 0 false positives on benign 0x3 GpuIdle bitmask, got %+v", idleRep)
	}

	// 2. Active thermal slowdown (0x20 | 0x40 = 0x60 = 96) + 87C + slow TPOT must fire
	thermSnap := &snapshot.Snapshot{
		Window: win,
		Pods: []snapshot.PodSnapshot{
			{Name: "model-server-gpu", Namespace: "genai", Workload: "deployment/model-server", NodeName: "gpu-node-1"},
		},
		Traces: []snapshot.TraceSummary{
			{
				TraceID:              "tr-therm-1",
				StartTime:            t0.Add(30 * time.Second),
				EndTime:              t0.Add(35 * time.Second),
				TimeToFirstTokenMs:   180,
				TimePerOutputTokenMs: 125,
				ClientNamespace:      "genai",
			},
		},
		Metrics: map[string]snapshot.Series{
			"dcgm_clock_throttle_reasons": {
				Streams: []snapshot.MetricStream{{
					Labels:  map[string]string{"Hostname": "gpu-node-1", "gpu": "0"},
					Samples: []snapshot.MetricSample{{Timestamp: t0.Add(25 * time.Second), Value: float64(0x61)}}, // 0x60 + 0x1
				}},
			},
			"dcgm_gpu_temp": {
				Streams: []snapshot.MetricStream{{
					Labels:  map[string]string{"Hostname": "gpu-node-1", "gpu": "0"},
					Samples: []snapshot.MetricSample{{Timestamp: t0.Add(25 * time.Second), Value: 87.5}},
				}},
			},
		},
	}
	thermRep := AugmentReport(thermSnap, snapshot.Report{Status: snapshot.StatusUnknown, Window: win})
	if thermRep.Status != snapshot.StatusDiagnosed || len(thermRep.TopCauses) != 1 || thermRep.TopCauses[0].Cause != snapshot.CauseGPUThrottlingOrXID {
		t.Fatalf("expected gpu_throttling_or_xid, got %+v", thermRep)
	}
	if !strings.Contains(thermRep.TopCauses[0].Summary, "THERMAL_SLOWDOWN") {
		t.Fatalf("expected THERMAL_SLOWDOWN in summary: %s", thermRep.TopCauses[0].Summary)
	}
}

func TestGPUXIDFaultIsolatesTargetNodeOnly(t *testing.T) {
	t0, win := baseGPUWindow()
	snap := &snapshot.Snapshot{
		Window: win,
		Pods: []snapshot.PodSnapshot{
			{Name: "model-server-gpu", Namespace: "genai", Workload: "deployment/model-server", NodeName: "gpu-node-1"},
			{Name: "batch-job", Namespace: "noise", Workload: "job/batch", NodeName: "gpu-node-99"},
		},
		Metrics: map[string]snapshot.Series{
			"dcgm_xid_errors": {
				Streams: []snapshot.MetricStream{
					{
						// Unrelated node in noise namespace: must be ignored!
						Labels:  map[string]string{"Hostname": "gpu-node-99", "gpu": "0"},
						Samples: []snapshot.MetricSample{{Timestamp: t0.Add(15 * time.Second), Value: 79}},
					},
				},
			},
		},
	}
	repDecoy := AugmentReport(snap, snapshot.Report{Status: snapshot.StatusUnknown, Window: win})
	if repDecoy.Status != snapshot.StatusUnknown {
		t.Fatalf("expected decoy node XID to be ignored, got %+v", repDecoy)
	}

	// Now inject XID 79 on target gpu-node-1
	snap.Metrics["dcgm_xid_errors"] = snapshot.Series{
		Streams: []snapshot.MetricStream{{
			Labels:  map[string]string{"Hostname": "gpu-node-1", "UUID": "GPU-a100-0"},
			Samples: []snapshot.MetricSample{{Timestamp: t0.Add(20 * time.Second), Value: 79}},
		}},
	}
	repReal := AugmentReport(snap, snapshot.Report{Status: snapshot.StatusUnknown, Window: win})
	if repReal.Status != snapshot.StatusDiagnosed || repReal.TopCauses[0].Cause != snapshot.CauseGPUThrottlingOrXID || !strings.Contains(repReal.TopCauses[0].Summary, "XID 79") {
		t.Fatalf("expected XID 79 diagnosis on target node, got %+v", repReal)
	}
}
