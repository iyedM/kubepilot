package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPStreamableHTTPLifecycleAndAllTools(t *testing.T) {
	srv := New(Config{
		CostEstimator: stubCostEstimator{},
	})

	// 1. GET /mcp discovery endpoint
	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /mcp status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	if !strings.Contains(getRec.Body.String(), `"mode":"read-only"`) && !strings.Contains(getRec.Body.String(), `"mode": "read-only"`) {
		t.Fatalf("expected read-only mode in GET /mcp discovery: %s", getRec.Body.String())
	}

	postRPC := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 2. initialize (negotiating 2025-03-26)
	initRec := postRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","clientInfo":{"name":"test-client","version":"1.0"}}}`)
	if initRec.Code != http.StatusOK {
		t.Fatalf("initialize status=%d body=%s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Result  struct {
			ProtocolVersion string `json:"protocolVersion"`
			Instructions    string `json:"instructions"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initResp.Result.ProtocolVersion != "2025-03-26" || initResp.Result.ServerInfo.Name != "kubepilot" || !strings.Contains(initResp.Result.Instructions, "REQUIRES HUMAN APPROVAL") {
		t.Fatalf("unexpected initialize result: %+v", initResp)
	}

	// 3. Notification (notifications/initialized) must return 202 Accepted with empty body
	notifRec := postRPC(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if notifRec.Code != http.StatusAccepted || notifRec.Body.Len() != 0 {
		t.Fatalf("expected 202 Accepted empty body for notification, got code=%d body=%q", notifRec.Code, notifRec.Body.String())
	}

	// 4. tools/list — verify all 6 tools carry readOnlyHint=true & destructiveHint=false
	listRec := postRPC(`{"jsonrpc":"2.0","id":"req-tools","method":"tools/list"}`)
	if listRec.Code != http.StatusOK {
		t.Fatalf("tools/list status=%d", listRec.Code)
	}
	var listResp struct {
		ID     string `json:"id"`
		Result struct {
			Tools []MCPTool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if listResp.ID != "req-tools" || len(listResp.Result.Tools) != 6 {
		t.Fatalf("expected 6 tools and preserved string ID, got id=%q len=%d", listResp.ID, len(listResp.Result.Tools))
	}
	for _, tool := range listResp.Result.Tools {
		if !tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint {
			t.Fatalf("tool %q violated read-only / non-destructive annotation invariant: %+v", tool.Name, tool.Annotations)
		}
	}

	// 5. tools/call -> kubepilot_diagnose on recorded dev CPU throttling run
	runDir := filepath.Join("..", "..", "eval", "runs", "dev", "dev--cpu-throttle--limit-300m--r1")
	diagPayload := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"kubepilot_diagnose","arguments":{"run_dir":%q}}}`, runDir)
	diagRec := postRPC(diagPayload)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("kubepilot_diagnose status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	var diagResp struct {
		Result MCPCallToolResult `json:"result"`
	}
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diagResp); err != nil {
		t.Fatalf("unmarshal diagnose tool result: %v", err)
	}
	if diagResp.Result.IsError || len(diagResp.Result.Content) != 1 {
		t.Fatalf("unexpected tool error: %+v", diagResp.Result)
	}
	var diagnosedInc IncidentRecord
	if err := json.Unmarshal([]byte(diagResp.Result.Content[0].Text), &diagnosedInc); err != nil {
		t.Fatalf("unmarshal IncidentRecord from MCP text block: %v", err)
	}
	if diagnosedInc.ID != "dev--cpu-throttle--limit-300m--r1" || len(diagnosedInc.Report.TopCauses) == 0 || string(diagnosedInc.Report.TopCauses[0].Cause) != "cpu_throttling" {
		t.Fatalf("unexpected diagnosed incident: %+v", diagnosedInc)
	}
	if diagnosedInc.Telemetry != nil {
		t.Fatalf("expected heavy Telemetry series to be omitted from compact MCP response")
	}

	// 6. tools/call -> kubepilot_list_incidents, kubepilot_audit_security, kubepilot_synthesize_gitops_pr
	batchPayload := `[
		{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"kubepilot_list_incidents","arguments":{"cause":"cpu_throttling"}}},
		{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"kubepilot_audit_security","arguments":{"incident_id":"dev--cpu-throttle--limit-300m--r1"}}},
		{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"kubepilot_synthesize_gitops_pr","arguments":{"incident_id":"dev--cpu-throttle--limit-300m--r1"}}},
		{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"kubepilot_simulate_what_if","arguments":{"cfs_throttled_pct":85,"decoy_noise_oom":true}}}
	]`
	batchRec := postRPC(batchPayload)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("batch POST /mcp status=%d body=%s", batchRec.Code, batchRec.Body.String())
	}
	var batchResps []struct {
		ID     int               `json:"id"`
		Result MCPCallToolResult `json:"result"`
	}
	if err := json.Unmarshal(batchRec.Body.Bytes(), &batchResps); err != nil {
		t.Fatalf("unmarshal batch response: %v", err)
	}
	if len(batchResps) != 4 {
		t.Fatalf("expected 4 batch responses, got %d", len(batchResps))
	}
	for _, br := range batchResps {
		if br.Result.IsError || len(br.Result.Content) == 0 {
			t.Fatalf("batch item id=%d failed: %+v", br.ID, br.Result)
		}
	}
	if !strings.Contains(batchResps[1].Result.Content[0].Text, "PSS-Restricted") {
		t.Fatalf("expected PSS-Restricted in security audit response: %s", batchResps[1].Result.Content[0].Text)
	}
	if !strings.Contains(batchResps[2].Result.Content[0].Text, "kind: Kustomization") {
		t.Fatalf("expected Kustomization YAML in gitops PR response: %s", batchResps[2].Result.Content[0].Text)
	}
	if !strings.Contains(batchResps[3].Result.Content[0].Text, `"cause": "cpu_throttling"`) {
		t.Fatalf("expected cpu_throttling from what-if simulation with decoy OOM: %s", batchResps[3].Result.Content[0].Text)
	}

	// 7. resources/list & resources/read & prompts/get
	resReadRec := postRPC(`{"jsonrpc":"2.0","id":20,"method":"resources/read","params":{"uri":"kubepilot://engine/metadata"}}`)
	if resReadRec.Code != http.StatusOK || !strings.Contains(resReadRec.Body.String(), "201576af596e12588aa27aa2e3586dd576af5fd8") {
		t.Fatalf("unexpected resources/read response: %s", resReadRec.Body.String())
	}

	promptGetRec := postRPC(`{"jsonrpc":"2.0","id":21,"method":"prompts/get","params":{"name":"explain-incident","arguments":{"incident_id":"dev--cpu-throttle--limit-300m--r1"}}}`)
	if promptGetRec.Code != http.StatusOK || !strings.Contains(promptGetRec.Body.String(), "Controlled SRE Explanation Assistant") {
		t.Fatalf("unexpected prompts/get response: %s", promptGetRec.Body.String())
	}

	// 8. Error handling: unknown method (-32601) and malformed JSON (-32700)
	unkRec := postRPC(`{"jsonrpc":"2.0","id":99,"method":"cluster/deleteAll"}`)
	if !strings.Contains(unkRec.Body.String(), "-32601") {
		t.Fatalf("expected -32601 Method not found, got: %s", unkRec.Body.String())
	}
	badJSONRec := postRPC(`{"jsonrpc":"2.0", broken`)
	if !strings.Contains(badJSONRec.Body.String(), "-32700") {
		t.Fatalf("expected -32700 Parse error, got: %s", badJSONRec.Body.String())
	}
}

func TestMCPStdioNewlineAndContentLengthFraming(t *testing.T) {
	srv := New(Config{})

	// 1. Standard MCP newline-delimited stdio stream
	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n")

	var out bytes.Buffer
	if err := srv.ServeMCPStdio(context.Background(), &in, &out); err != nil {
		t.Fatalf("ServeMCPStdio newline mode: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected exactly 2 responses (notification must not emit a line), got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"protocolVersion":"2024-11-05"`) || !strings.Contains(lines[1], `"id":2`) {
		t.Fatalf("unexpected stdio lines:\n%s", out.String())
	}

	// 2. Content-Length framed stdio stream
	msg := `{"jsonrpc":"2.0","id":7,"method":"resources/list"}`
	framedIn := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(msg), msg)
	var framedOut bytes.Buffer
	if err := srv.ServeMCPStdio(context.Background(), strings.NewReader(framedIn), &framedOut); err != nil {
		t.Fatalf("ServeMCPStdio Content-Length mode: %v", err)
	}
	if !strings.HasPrefix(framedOut.String(), "Content-Length: ") || !strings.Contains(framedOut.String(), "kubepilot://engine/metadata") {
		t.Fatalf("unexpected Content-Length framed output:\n%s", framedOut.String())
	}
}

func TestMCPAndSimulatorVLLMKVCacheAndGPUXID(t *testing.T) {
	srv := New(Config{CostEstimator: stubCostEstimator{}})

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{
		"jsonrpc":"2.0",
		"id":42,
		"method":"tools/call",
		"params":{
			"name":"kubepilot_simulate_what_if",
			"arguments":{
				"scenario_name":"vllm-kv-spike",
				"vllm_kv_cache_pct":96.5,
				"vllm_requests_waiting":8,
				"vllm_preemptions":5
			}
		}
	}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP simulate vLLM status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "vllm_kv_cache_saturation") || !strings.Contains(rec.Body.String(), "--enable-chunked-prefill") {
		t.Fatalf("expected vllm_kv_cache_saturation and chunked-prefill GitOps patch, got:\n%s", rec.Body.String())
	}
}
