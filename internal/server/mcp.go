// Package server — Model Context Protocol (MCP) read-only server transport.
//
// This file implements a zero-dependency MCP server (JSON-RPC 2.0 over stdio
// and Streamable HTTP at /mcp) exposing KubePilot's deterministic diagnosis
// engine, FinOps 2.0 unit-economics estimator, PSS-Restricted security auditor,
// and human-gated GitOps PR synthesizer to MCP-compatible clients (Claude Code,
// Claude Desktop, Cursor, VS Code, Gemini CLI, LangGraph).
//
// Design invariants (per CLAUDE.md):
//   - Strictly read-only on the Kubernetes cluster (readOnlyHint=true, destructiveHint=false).
//   - Zero LLM in the diagnosis path: MCP tools invoke the deterministic Go rules
//     and return structured, timestamped evidence + ruled-out hypotheses.
//   - Zero prompt/PII exposure in tool responses, resources, or prompts.
package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iyedM/kubepilot/internal/collector/offline"
	"github.com/iyedM/kubepilot/internal/snapshot"
)

const (
	mcpLatestProtocolVersion   = "2025-03-26"
	mcpBaselineProtocolVersion = "2024-11-05"
	mcpServerName              = "kubepilot"
	mcpServerVersion           = "0.3.0"
	maxMCPBodyBytes            = 4 * 1024 * 1024 // 4 MiB safety cap
)

// JSON-RPC 2.0 standard error codes.
const (
	jsonErrParseError     = -32700
	jsonErrInvalidRequest = -32600
	jsonErrMethodNotFound = -32601
	jsonErrInvalidParams  = -32602
	jsonErrInternal       = -32603
)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// MCPToolAnnotations communicates KubePilot's read-only, non-destructive
// contract directly to MCP hosts (Claude Code, Cursor, VS Code).
type MCPToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    bool   `json:"readOnlyHint"`
	DestructiveHint bool   `json:"destructiveHint"`
	IdempotentHint  bool   `json:"idempotentHint"`
	OpenWorldHint   bool   `json:"openWorldHint"`
}

// MCPTool describes a single deterministic tool exposed via tools/list.
type MCPTool struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	InputSchema map[string]any     `json:"inputSchema"`
	Annotations MCPToolAnnotations `json:"annotations"`
}

// MCPContentBlock is a single item inside a tools/call result content array.
type MCPContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// MCPCallToolResult is the MCP tools/call response payload.
type MCPCallToolResult struct {
	Content []MCPContentBlock `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

// MCPResource describes a read-only URI resource exposed via resources/list.
type MCPResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MIMEType    string `json:"mimeType"`
}

// MCPPrompt describes a grounded prompt template exposed via prompts/list.
type MCPPrompt struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Arguments   []MCPPromptArgument `json:"arguments,omitempty"`
}

// MCPPromptArgument describes one argument of an MCPPrompt.
type MCPPromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

func mcpSystemInstructions() string {
	return strings.Join([]string{
		"KubePilot is a deterministic, strictly read-only Kubernetes root-cause diagnosis engine for GenAI workloads (0 LLM calls in the diagnosis path).",
		"1. Always invoke kubepilot_diagnose or kubepilot_get_incident first to obtain verified TopCauses, UTC evidence timestamps, and ruled-out hypotheses.",
		"2. Never invent or guess a root cause outside TopCauses; when status is 'unknown', preserve honest abstention.",
		"3. Every claim you present to the operator must cite the exact UTC timestamp and telemetry source from the Evidence array.",
		"4. KubePilot has zero write RBAC; explicitly label any cluster-mutating step from kubepilot_synthesize_gitops_pr with [REQUIRES HUMAN APPROVAL].",
	}, "\n")
}

// MCPTools returns the canonical list of read-only deterministic MCP tools.
func MCPTools() []MCPTool {
	readOnlyAnnot := func(title string) MCPToolAnnotations {
		return MCPToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			DestructiveHint: false,
			IdempotentHint:  true,
			OpenWorldHint:   false,
		}
	}

	return []MCPTool{
		{
			Name:        "kubepilot_diagnose",
			Description: "Run KubePilot's deterministic 8-rule Go engine over a live Kubernetes window, OpenTelemetry trace_id, offline run_dir, or snapshot JSON file. Correlates OTel GenAI spans, Prometheus/cAdvisor (CFS, Linux PSI) metrics, and Kubernetes Events in <0.5s without mutating the cluster.",
			Annotations: readOnlyAnnot("Diagnose Slow or Failing GenAI Workload"),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"namespace": map[string]any{
						"type":        "string",
						"description": "Target Kubernetes workload namespace (defaults to 'genai').",
					},
					"trace_id": map[string]any{
						"type":        "string",
						"description": "Optional OpenTelemetry trace ID to isolate.",
					},
					"from": map[string]any{
						"type":        "string",
						"description": "Optional RFC3339 UTC start timestamp of the analysis window.",
					},
					"to": map[string]any{
						"type":        "string",
						"description": "Optional RFC3339 UTC end timestamp of the analysis window.",
					},
					"run_dir": map[string]any{
						"type":        "string",
						"description": "Optional path to a recorded offline evaluation run directory (e.g. 'eval/runs/dev/dev--cpu-throttle--limit-300m--r1').",
					},
					"snapshot_path": map[string]any{
						"type":        "string",
						"description": "Optional path to a serialized snapshot.Snapshot JSON file.",
					},
				},
			},
		},
		{
			Name:        "kubepilot_list_incidents",
			Description: "List incidents stored in KubePilot with optional filtering by diagnosis status ('diagnosed' or 'unknown') or root cause (e.g. 'cpu_throttling', 'oom_killed', 'host_cpu_contention').",
			Annotations: readOnlyAnnot("List Diagnosed Incidents"),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{
						"type":        "string",
						"description": "Optional status filter: 'diagnosed' or 'unknown'.",
					},
					"cause": map[string]any{
						"type":        "string",
						"description": "Optional primary/top cause filter (e.g. 'cpu_throttling', 'oom_killed', 'unschedulable', 'readiness_failing', 'cold_start', 'config_change', 'host_cpu_contention', 'unknown_no_infrastructure_cause').",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of incidents to return (default 20, max 100).",
					},
				},
			},
		},
		{
			Name:        "kubepilot_get_incident",
			Description: "Retrieve the complete deterministic root-cause report, UTC evidence items, baseline-vs-incident delta metrics, OpenCost FinOps 2.0 unit economics, and ruled-out hypotheses for an incident ID.",
			Annotations: readOnlyAnnot("Get Incident Evidence & FinOps Report"),
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"incident_id"},
				"properties": map[string]any{
					"incident_id": map[string]any{
						"type":        "string",
						"description": "Incident identifier (e.g. 'inc-0001' or 'dev--cpu-throttle--limit-300m--r1').",
					},
				},
			},
		},
		{
			Name:        "kubepilot_audit_security",
			Description: "Evaluate the 6-check DevSecOps & Kubernetes Pod Security Standards (PSS-Restricted) posture audit and remediation patch safety guard for a diagnosed incident.",
			Annotations: readOnlyAnnot("Audit Workload & Patch PSS-Restricted Posture"),
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"incident_id"},
				"properties": map[string]any{
					"incident_id": map[string]any{
						"type":        "string",
						"description": "Incident identifier to audit.",
					},
				},
			},
		},
		{
			Name:        "kubepilot_synthesize_gitops_pr",
			Description: "Synthesize the 5-channel signal resilience matrix, human-gated 4-step SRE runbook, and ready-to-review Kustomize/ArgoCD GitOps Pull Request bundle (YAML patch + FinOps/PSS PR body) for an incident. Never mutates the cluster.",
			Annotations: readOnlyAnnot("Synthesize Human-Gated Runbook & GitOps PR"),
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"incident_id"},
				"properties": map[string]any{
					"incident_id": map[string]any{
						"type":        "string",
						"description": "Incident identifier for which to build the SRE runbook and GitOps PR plan.",
					},
				},
			},
		},
		{
			Name:        "kubepilot_simulate_what_if",
			Description: "Run a synthetic multi-signal What-If fault scenario (CFS CPU throttling, OOMKill, Linux PSI noisy neighbor, readiness failure, cold start, pre-inference app delay, decoy OOM) through the unmodified deterministic Go rule engine.",
			Annotations: readOnlyAnnot("Simulate What-If Fault Scenario"),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scenario_name":              map[string]any{"type": "string", "description": "Optional label for the simulated scenario."},
					"namespace":                  map[string]any{"type": "string", "description": "Target namespace (default 'genai')."},
					"cfs_throttled_pct":          map[string]any{"type": "number", "description": "Simulated cAdvisor CFS throttled period percentage (0..100)."},
					"oom_killed":                 map[string]any{"type": "boolean", "description": "Inject container exitCode=137 OOMKilled state."},
					"oom_target":                 map[string]any{"type": "string", "description": "Target container for OOM ('model-server' or 'chat-api')."},
					"unschedulable_reason":       map[string]any{"type": "string", "description": "Optional FailedScheduling reason: '', 'insufficient_cpu', 'node_taint', 'pvc_unbound', 'node_selector'."},
					"readiness_probe_mode":       map[string]any{"type": "string", "description": "Optional readiness fault: '', 'http_404', 'initial_delay_600'."},
					"cold_start_init_sec":        map[string]any{"type": "number", "description": "Init-container model fetch duration in seconds (0..180)."},
					"config_threads":             map[string]any{"type": "integer", "description": "Inference server --threads flag (4 = healthy, 1 = regression)."},
					"host_psi_ms_per_sec":        map[string]any{"type": "number", "description": "Linux PSI CPU waiting stall rate in ms/s (0..150)."},
					"app_pre_inference_gap_ms":   map[string]any{"type": "number", "description": "Pre-inference gap before GenAI client span in ms (0..3000)."},
					"vllm_kv_cache_pct":          map[string]any{"type": "number", "description": "Simulated vLLM PagedAttention GPU KV-cache utilization percentage (0..100)."},
					"vllm_requests_waiting":      map[string]any{"type": "integer", "description": "Simulated queued vLLM requests waiting on KV blocks."},
					"vllm_preemptions":           map[string]any{"type": "integer", "description": "Simulated vLLM sequence preemptions in window."},
					"gpu_clock_throttle_bitmask": map[string]any{"type": "integer", "description": "Simulated NVML DCGM_FI_DEV_CLOCK_THROTTLE_REASONS bitmask (e.g. 96 = SW+HW thermal slowdown)."},
					"gpu_xid_code":               map[string]any{"type": "integer", "description": "Simulated NVIDIA DCGM XID hardware fault code (e.g. 31, 48, 79)."},
					"gpu_temp_celsius":           map[string]any{"type": "number", "description": "Simulated GPU temperature in °C."},
					"decoy_noise_oom":            map[string]any{"type": "boolean", "description": "Inject an unrelated OOMKilled pod in the 'noise' namespace to verify zero false attribution."},
				},
			},
		},
	}
}

func mcpResources() []MCPResource {
	return []MCPResource{
		{
			URI:         "kubepilot://engine/metadata",
			Name:        "KubePilot Deterministic Engine Metadata",
			Description: "Read-only RBAC contract, frozen internal/rules Git tree hash, and closed 8-cause v1 catalog.",
			MIMEType:    "application/json",
		},
		{
			URI:         "kubepilot://incidents/recent",
			Name:        "Recent Diagnosed Incidents",
			Description: "Compact JSON snapshot of the most recent incidents in KubePilot's store.",
			MIMEType:    "application/json",
		},
	}
}

func mcpPrompts() []MCPPrompt {
	return []MCPPrompt{
		{
			Name:        "explain-incident",
			Description: "Generate a strictly grounded, zero-hallucination SRE incident explanation and human-gated remediation briefing from verified KubePilot evidence.",
			Arguments: []MCPPromptArgument{
				{
					Name:        "incident_id",
					Description: "Diagnosed KubePilot incident ID (e.g. 'dev--cpu-throttle--limit-300m--r1').",
					Required:    true,
				},
			},
		},
	}
}

// ServeMCPStdio serves the Model Context Protocol over an input/output stream
// pair (typically os.Stdin and os.Stdout). It supports both newline-delimited
// JSON-RPC 2.0 (standard MCP stdio transport) and Content-Length framed
// messages for broad client compatibility.
func (s *Server) ServeMCPStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, 64*1024)
	var writeMu sync.Mutex

	writeLine := func(payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if _, err := out.Write(append(payload, '\n')); err != nil {
			return err
		}
		return nil
	}

	writeFramed := func(payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		hdr := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(payload))
		if _, err := io.WriteString(out, hdr); err != nil {
			return err
		}
		_, err := out.Write(payload)
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		line, err := reader.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 {
					if respBytes, ok := s.processMCPPayload(ctx, trimmed); ok {
						_ = writeLine(respBytes)
					}
				}
				return nil
			}
			return err
		}

		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		// Support optional Content-Length header framing if used by an inspector.
		lower := strings.ToLower(string(trimmed))
		if strings.HasPrefix(lower, "content-length:") {
			valStr := strings.TrimSpace(string(trimmed)[len("content-length:"):])
			n, convErr := strconv.Atoi(valStr)
			if convErr != nil || n <= 0 || n > maxMCPBodyBytes {
				return fmt.Errorf("invalid MCP Content-Length %q", valStr)
			}
			// Consume remaining header lines until blank line.
			for {
				hdrLine, hdrErr := reader.ReadBytes('\n')
				if hdrErr != nil {
					return hdrErr
				}
				if len(bytes.TrimSpace(hdrLine)) == 0 {
					break
				}
			}
			body := make([]byte, n)
			if _, readErr := io.ReadFull(reader, body); readErr != nil {
				return readErr
			}
			if respBytes, ok := s.processMCPPayload(ctx, bytes.TrimSpace(body)); ok {
				if wErr := writeFramed(respBytes); wErr != nil {
					return wErr
				}
			}
			continue
		}

		if respBytes, ok := s.processMCPPayload(ctx, trimmed); ok {
			if wErr := writeLine(respBytes); wErr != nil {
				return wErr
			}
		}
	}
}

// handleMCP implements the MCP Streamable HTTP endpoint (/mcp).
//   - GET /mcp returns read-only server discovery metadata.
//   - POST /mcp processes single or batch JSON-RPC 2.0 MCP messages.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"service":         mcpServerName,
			"version":         mcpServerVersion,
			"protocol":        "Model Context Protocol (Streamable HTTP / JSON-RPC 2.0)",
			"protocolVersion": mcpLatestProtocolVersion,
			"mode":            "read-only",
			"toolsCount":      len(MCPTools()),
			"resourcesCount":  len(mcpResources()),
			"promptsCount":    len(mcpPrompts()),
		})
		return

	case http.MethodPost:
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxMCPBodyBytes))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &jsonRPCError{Code: jsonErrParseError, Message: "failed to read request body"},
			})
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &jsonRPCError{Code: jsonErrInvalidRequest, Message: "empty JSON-RPC payload"},
			})
			return
		}

		respBytes, hasResponse := s.processMCPPayload(r.Context(), trimmed)
		if !hasResponse {
			// Pure JSON-RPC notification(s): per MCP Streamable HTTP spec, return 202 Accepted.
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBytes)
		return

	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed; use GET or POST")
	}
}

func (s *Server) processMCPPayload(ctx context.Context, payload []byte) ([]byte, bool) {
	if len(payload) > 0 && payload[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(payload, &batch); err != nil || len(batch) == 0 {
			resp := jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &jsonRPCError{Code: jsonErrInvalidRequest, Message: "invalid JSON-RPC batch"},
			}
			b, _ := json.Marshal(resp)
			return b, true
		}
		var responses []jsonRPCResponse
		for _, item := range batch {
			if resp, ok := s.dispatchMCPSingle(ctx, item); ok {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			return nil, false
		}
		b, _ := json.Marshal(responses)
		return b, true
	}

	resp, ok := s.dispatchMCPSingle(ctx, payload)
	if !ok {
		return nil, false
	}
	b, _ := json.Marshal(resp)
	return b, true
}

func (s *Server) dispatchMCPSingle(ctx context.Context, raw []byte) (jsonRPCResponse, bool) {
	var req jsonRPCRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &jsonRPCError{Code: jsonErrParseError, Message: fmt.Sprintf("invalid JSON: %v", err)},
		}, true
	}

	isNotification := len(req.ID) == 0
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &jsonRPCError{Code: jsonErrInvalidRequest, Message: "jsonrpc must be '2.0' and method must be non-empty"},
		}, true
	}

	// JSON-RPC notifications (e.g. notifications/initialized, notifications/cancelled) never emit a response.
	if isNotification {
		return jsonRPCResponse{}, false
	}

	res, rpcErr := s.handleMCPMethod(ctx, req.Method, req.Params)
	if rpcErr != nil {
		return jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   rpcErr,
		}, true
	}
	return jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  res,
	}, true
}

func (s *Server) handleMCPMethod(ctx context.Context, method string, params json.RawMessage) (any, *jsonRPCError) {
	switch method {
	case "initialize":
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(params) > 0 {
			_ = json.Unmarshal(params, &initParams)
		}
		negotiated := mcpBaselineProtocolVersion
		if initParams.ProtocolVersion == mcpLatestProtocolVersion {
			negotiated = mcpLatestProtocolVersion
		}
		return map[string]any{
			"protocolVersion": negotiated,
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"subscribe": false, "listChanged": false},
				"prompts":   map[string]any{"listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    mcpServerName,
				"version": mcpServerVersion,
			},
			"instructions": mcpSystemInstructions(),
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return map[string]any{
			"tools": MCPTools(),
		}, nil

	case "tools/call":
		var callParams struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &callParams); err != nil || strings.TrimSpace(callParams.Name) == "" {
			return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "tools/call requires a non-empty 'name' field"}
		}
		return s.callMCPTool(ctx, callParams.Name, callParams.Arguments)

	case "resources/list":
		return map[string]any{
			"resources": mcpResources(),
		}, nil

	case "resources/read":
		var readParams struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(params, &readParams); err != nil || strings.TrimSpace(readParams.URI) == "" {
			return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "resources/read requires a 'uri' field"}
		}
		return s.readMCPResource(readParams.URI)

	case "prompts/list":
		return map[string]any{
			"prompts": mcpPrompts(),
		}, nil

	case "prompts/get":
		var pParams struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		if err := json.Unmarshal(params, &pParams); err != nil || strings.TrimSpace(pParams.Name) == "" {
			return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "prompts/get requires a 'name' field"}
		}
		return s.getMCPPrompt(ctx, pParams.Name, pParams.Arguments)

	default:
		return nil, &jsonRPCError{Code: jsonErrMethodNotFound, Message: fmt.Sprintf("method %q not found", method)}
	}
}

func mcpToolSuccess(v any) (MCPCallToolResult, *jsonRPCError) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return MCPCallToolResult{
			IsError: true,
			Content: []MCPContentBlock{{Type: "text", Text: fmt.Sprintf("marshal tool output: %v", err)}},
		}, nil
	}
	return MCPCallToolResult{
		Content: []MCPContentBlock{{Type: "text", Text: string(b)}},
	}, nil
}

func mcpToolDomainError(msg string) (MCPCallToolResult, *jsonRPCError) {
	return MCPCallToolResult{
		IsError: true,
		Content: []MCPContentBlock{{Type: "text", Text: msg}},
	}, nil
}

func (s *Server) resolveIncidentForMCP(ctx context.Context, id string) (IncidentRecord, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return IncidentRecord{}, false
	}
	if inc, ok := s.GetIncident(id); ok {
		return inc, true
	}
	if !strings.Contains(id, "/") && !strings.Contains(id, "..") {
		for _, split := range []string{"dev", "test"} {
			candidate := filepath.Join("eval", "runs", split, id)
			if snap, meta, err := offline.LoadRunDir(candidate, offline.Options{
				SkewTolerance: s.cfg.LiveConfig.SkewTolerance,
			}); err == nil {
				rep := diagnoseSnapshot(snap)
				loaded := s.buildRecord(ctx, "run-dir", id, snap, rep)
				if meta != nil && meta.RunID != "" {
					loaded.ID = meta.RunID
				} else {
					loaded.ID = id
				}
				return s.RecordIncident(loaded), true
			}
		}
	}
	return IncidentRecord{}, false
}

func (s *Server) callMCPTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, *jsonRPCError) {
	switch name {
	case "kubepilot_diagnose":
		var args struct {
			Namespace    string `json:"namespace"`
			TraceID      string `json:"trace_id"`
			From         string `json:"from"`
			To           string `json:"to"`
			RunDir       string `json:"run_dir"`
			SnapshotPath string `json:"snapshot_path"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("invalid arguments: %v", err)}
			}
		}

		var fromTS, toTS time.Time
		var err error
		if strings.TrimSpace(args.From) != "" {
			fromTS, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(args.From))
			if err != nil {
				return mcpToolDomainError(fmt.Sprintf("invalid 'from' timestamp %q: %v", args.From, err))
			}
		}
		if strings.TrimSpace(args.To) != "" {
			toTS, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(args.To))
			if err != nil {
				return mcpToolDomainError(fmt.Sprintf("invalid 'to' timestamp %q: %v", args.To, err))
			}
		}

		dctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()

		var snap *snapshot.Snapshot
		source := "live"
		runID := ""

		switch {
		case strings.TrimSpace(args.SnapshotPath) != "":
			raw, readErr := os.ReadFile(strings.TrimSpace(args.SnapshotPath))
			if readErr != nil {
				return mcpToolDomainError(fmt.Sprintf("read snapshot_path: %v", readErr))
			}
			var parsed snapshot.Snapshot
			if unmErr := json.Unmarshal(raw, &parsed); unmErr != nil {
				return mcpToolDomainError(fmt.Sprintf("parse snapshot_path: %v", unmErr))
			}
			snap = &parsed
			source = "snapshot"
			runID = filepath.Base(args.SnapshotPath)

		case strings.TrimSpace(args.RunDir) != "":
			var meta *offline.RunMeta
			snap, meta, err = offline.LoadRunDir(strings.TrimSpace(args.RunDir), offline.Options{
				From:          fromTS,
				To:            toTS,
				TraceID:       strings.TrimSpace(args.TraceID),
				SkewTolerance: s.cfg.LiveConfig.SkewTolerance,
			})
			if err != nil {
				return mcpToolDomainError(fmt.Sprintf("load run_dir: %v", err))
			}
			source = "run-dir"
			if meta != nil && meta.RunID != "" {
				runID = meta.RunID
			} else {
				runID = filepath.Base(args.RunDir)
			}

		default:
			lcfg := s.cfg.LiveConfig
			if strings.TrimSpace(args.Namespace) != "" {
				lcfg.Namespace = strings.TrimSpace(args.Namespace)
			}
			lcfg.From = fromTS
			lcfg.To = toTS
			lcfg.TraceID = strings.TrimSpace(args.TraceID)
			snap, err = s.cfg.Collect(dctx, lcfg)
			if err != nil {
				return mcpToolDomainError(fmt.Sprintf("live collection failed: %v", err))
			}
		}

		rep := diagnoseSnapshot(snap)
		rec := s.buildRecord(dctx, source, runID, snap, rep)
		if runID != "" {
			rec.ID = runID
		}
		rec = s.RecordIncident(rec)
		// Strip heavy raw time-series arrays to keep MCP context compact and focused on verified evidence.
		compact := rec
		compact.Telemetry = nil
		return mcpToolSuccess(compact)

	case "kubepilot_list_incidents":
		var args struct {
			Status string `json:"status"`
			Cause  string `json:"cause"`
			Limit  int    `json:"limit"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("invalid arguments: %v", err)}
			}
		}
		limit := args.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}

		list := s.ListIncidents()
		var out []IncidentRecord
		for _, inc := range list {
			if args.Status != "" && string(inc.Report.Status) != args.Status {
				continue
			}
			if args.Cause != "" {
				matched := false
				for _, c := range inc.Report.TopCauses {
					if string(c.Cause) == args.Cause {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			c := inc
			c.Telemetry = nil
			out = append(out, c)
			if len(out) >= limit {
				break
			}
		}
		return mcpToolSuccess(map[string]any{
			"count":     len(out),
			"incidents": out,
		})

	case "kubepilot_get_incident":
		var args struct {
			IncidentID string `json:"incident_id"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.IncidentID) == "" {
			return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "kubepilot_get_incident requires 'incident_id'"}
		}
		inc, ok := s.resolveIncidentForMCP(ctx, args.IncidentID)
		if !ok {
			return mcpToolDomainError(fmt.Sprintf("incident %q not found", args.IncidentID))
		}
		compact := inc
		compact.Telemetry = nil
		return mcpToolSuccess(compact)

	case "kubepilot_audit_security":
		var args struct {
			IncidentID string `json:"incident_id"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.IncidentID) == "" {
			return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "kubepilot_audit_security requires 'incident_id'"}
		}
		inc, ok := s.resolveIncidentForMCP(ctx, args.IncidentID)
		if !ok {
			return mcpToolDomainError(fmt.Sprintf("incident %q not found", args.IncidentID))
		}
		return mcpToolSuccess(inc.Security)

	case "kubepilot_synthesize_gitops_pr":
		var args struct {
			IncidentID string `json:"incident_id"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.IncidentID) == "" {
			return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "kubepilot_synthesize_gitops_pr requires 'incident_id'"}
		}
		inc, ok := s.resolveIncidentForMCP(ctx, args.IncidentID)
		if !ok {
			return mcpToolDomainError(fmt.Sprintf("incident %q not found", args.IncidentID))
		}
		return mcpToolSuccess(map[string]any{
			"incidentId": inc.ID,
			"runbook":    inc.Runbook,
			"gitopsPr":   BuildGitOpsPRPlan(inc),
		})

	case "kubepilot_simulate_what_if":
		var args struct {
			ScenarioName            string  `json:"scenario_name"`
			Namespace               string  `json:"namespace"`
			CFSThrottledPct         float64 `json:"cfs_throttled_pct"`
			OOMKilled               bool    `json:"oom_killed"`
			OOMTarget               string  `json:"oom_target"`
			UnschedulableReason     string  `json:"unschedulable_reason"`
			ReadinessProbeMode      string  `json:"readiness_probe_mode"`
			ColdStartInitSec        float64 `json:"cold_start_init_sec"`
			ConfigThreads           int     `json:"config_threads"`
			HostPSIMsPerSec         float64 `json:"host_psi_ms_per_sec"`
			AppPreInferenceGapMs    float64 `json:"app_pre_inference_gap_ms"`
			VLLMKVCachePct          float64 `json:"vllm_kv_cache_pct"`
			VLLMRequestsWaiting     int     `json:"vllm_requests_waiting"`
			VLLMPreemptions         int     `json:"vllm_preemptions"`
			GPUClockThrottleBitmask uint64  `json:"gpu_clock_throttle_bitmask"`
			GPUXIDCode              int     `json:"gpu_xid_code"`
			GPUTempCelsius          float64 `json:"gpu_temp_celsius"`
			DecoyNoiseOOM           bool    `json:"decoy_noise_oom"`
		}
		if len(rawArgs) > 0 {
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("invalid arguments: %v", err)}
			}
		}
		snap := BuildSimulatedSnapshot(SimulateRequest{
			ScenarioName:            args.ScenarioName,
			Namespace:               args.Namespace,
			CFSThrottledPct:         args.CFSThrottledPct,
			OOMKilled:               args.OOMKilled,
			OOMTarget:               args.OOMTarget,
			UnschedulableReason:     args.UnschedulableReason,
			ReadinessProbeMode:      args.ReadinessProbeMode,
			ColdStartInitSec:        args.ColdStartInitSec,
			ConfigThreads:           args.ConfigThreads,
			HostPSIMsPerSec:         args.HostPSIMsPerSec,
			AppPreInferenceGapMs:    args.AppPreInferenceGapMs,
			VLLMKVCachePct:          args.VLLMKVCachePct,
			VLLMRequestsWaiting:     args.VLLMRequestsWaiting,
			VLLMPreemptions:         args.VLLMPreemptions,
			GPUClockThrottleBitmask: args.GPUClockThrottleBitmask,
			GPUXIDCode:              args.GPUXIDCode,
			GPUTempCelsius:          args.GPUTempCelsius,
			DecoyNoiseOOM:           args.DecoyNoiseOOM,
		})
		rep := diagnoseSnapshot(snap)
		rec := s.buildRecord(ctx, "mcp-simulator", args.ScenarioName, snap, rep)
		rec.Telemetry = nil
		return mcpToolSuccess(rec)

	default:
		return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("unknown MCP tool %q", name)}
	}
}

func (s *Server) readMCPResource(uri string) (any, *jsonRPCError) {
	switch uri {
	case "kubepilot://engine/metadata":
		meta := map[string]any{
			"name":                  mcpServerName,
			"version":               mcpServerVersion,
			"mode":                  "deterministic-read-only",
			"clusterWriteAccess":    false,
			"promptCapture":         false,
			"frozenRulesGitTree":    "201576af596e12588aa27aa2e3586dd576af5fd8",
			"supportedRootCausesV1": []string{"cpu_throttling", "oom_killed", "unschedulable", "readiness_failing", "cold_start", "config_change", "host_cpu_contention", "unknown_no_infrastructure_cause"},
		}
		b, _ := json.MarshalIndent(meta, "", "  ")
		return map[string]any{
			"contents": []map[string]any{
				{
					"uri":      uri,
					"mimeType": "application/json",
					"text":     string(b),
				},
			},
		}, nil

	case "kubepilot://incidents/recent":
		list := s.ListIncidents()
		if len(list) > 20 {
			list = list[:20]
		}
		compact := make([]IncidentRecord, len(list))
		for i := range list {
			compact[i] = list[i]
			compact[i].Telemetry = nil
		}
		b, _ := json.MarshalIndent(map[string]any{
			"count":     len(compact),
			"incidents": compact,
		}, "", "  ")
		return map[string]any{
			"contents": []map[string]any{
				{
					"uri":      uri,
					"mimeType": "application/json",
					"text":     string(b),
				},
			},
		}, nil

	default:
		return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("resource %q not found", uri)}
	}
}

func (s *Server) getMCPPrompt(ctx context.Context, name string, args map[string]string) (any, *jsonRPCError) {
	if name != "explain-incident" {
		return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("prompt %q not found", name)}
	}
	incID := ""
	if args != nil {
		incID = strings.TrimSpace(args["incident_id"])
	}
	if incID == "" {
		return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: "prompt 'explain-incident' requires argument 'incident_id'"}
	}
	inc, ok := s.resolveIncidentForMCP(ctx, incID)
	if !ok {
		return nil, &jsonRPCError{Code: jsonErrInvalidParams, Message: fmt.Sprintf("incident %q not found", incID)}
	}
	exp := BuildCopilotExplanation(ctx, inc, ExplainRequest{})
	promptText := fmt.Sprintf("%s\n\nGrounded KubePilot Evidence JSON:\n```json\n%s\n```", exp.SystemPrompt, exp.GroundedContextJSON)

	return map[string]any{
		"description": fmt.Sprintf("Grounded SRE explanation prompt for KubePilot incident %s", inc.ID),
		"messages": []map[string]any{
			{
				"role": "user",
				"content": map[string]any{
					"type": "text",
					"text": promptText,
				},
			},
		},
	}, nil
}
