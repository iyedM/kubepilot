# KubePilot — Native Read-Only Model Context Protocol (MCP) Server

KubePilot ships a built-in, zero-dependency **Model Context Protocol (MCP)** server (JSON-RPC 2.0 over **stdio** and **Streamable HTTP `/mcp`**) so AI coding assistants and incident agents (**Claude Code**, **Claude Desktop**, **Cursor**, **VS Code**, **Gemini CLI**, **LangGraph**) can query KubePilot's deterministic root-cause engine without sifting through raw noisy telemetry or holding cluster write permissions.

---

## Why Use KubePilot as an MCP Server Instead of Raw `kubectl` / PromQL MCP?

| Dimension | Raw `kubectl` / PromQL MCP Tools | KubePilot Deterministic MCP Server |
|---|---|---|
| **Root-Cause Math** | LLM attempts rate ratios & timestamp intersections in-context (prone to decoy distraction) | **Deterministic Go Engine** computes exact CFS ratios, Linux PSI stall rates, and UTC span overlaps in `< 0.5 s` |
| **Token Cost & Latency** | `30k–50k+` tokens across multi-turn tool calls (`15–30s+`) | **`< 2k` tokens** single compact `IncidentRecord` JSON (`< 0.5s`) |
| **Prompt & PII Privacy** | Risk of streaming raw pod logs or OTel `gen_ai.prompt` payloads to cloud LLMs | **Zero Prompt Capture** (`internal/genai` strips prompt/completion text at ingestion) |
| **Cluster Safety** | Destructive `kubectl` verbs if misconfigured | **`readOnlyHint: true`, `destructiveHint: false`** across all 6 tools; zero write RBAC |

---

## Quick Configuration (`.mcp.json` / Claude Code / Cursor / Claude Desktop)

### Option A: Local `stdio` Transport (`why-slow --mcp-stdio` or `kubepilot-server --mcp-stdio`)

Add the following to `.mcp.json` (Claude Code / Cursor) or `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "kubepilot": {
      "command": "/path/to/kubepilot/bin/kubepilot-server",
      "args": [
        "--mcp-stdio",
        "--namespace", "genai",
        "--seed-runs-dir", "/path/to/kubepilot/eval/runs/dev"
      ]
    }
  }
}
```

Or using the native `kubectl` plugin binary directly against your current kubeconfig context:

```json
{
  "mcpServers": {
    "kubepilot": {
      "command": "kubectl-why_slow",
      "args": ["--mcp-stdio", "--namespace", "genai"]
    }
  }
}
```

### Option B: In-Cluster / Remote Streamable HTTP Transport (`POST /mcp`)

Any running `kubepilot-server` automatically serves MCP Streamable HTTP (`2025-03-26` / `2024-11-05`) on `/mcp`:

```sh
curl -s http://127.0.0.1:8090/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | jq .
```

---

## Exposed MCP Primitives

### 1. Tools (`tools/list` & `tools/call`)
All 6 tools advertise `readOnlyHint: true` and `destructiveHint: false`:

1. **`kubepilot_diagnose`** — Run the 8-rule deterministic Go engine on a live cluster window (`namespace`, `from`, `to`, `trace_id`), offline `run_dir`, or `snapshot_path`.
2. **`kubepilot_list_incidents`** — List recorded incidents filtered by `status` (`diagnosed` / `unknown`) or `cause` (`cpu_throttling`, `oom_killed`, `host_cpu_contention`, etc.).
3. **`kubepilot_get_incident`** — Retrieve verified `TopCauses`, UTC `Evidence`, FinOps 2.0 unit economics, and ruled-out hypotheses for an `incident_id`.
4. **`kubepilot_audit_security`** — Run the 6-check Kubernetes Pod Security Standards (`PSS-Restricted`) & RBAC posture audit for an `incident_id`.
5. **`kubepilot_synthesize_gitops_pr`** — Generate the 5-channel signal resilience matrix, 4-step human-gated SRE runbook, and Kustomize/ArgoCD GitOps PR bundle (`GitOpsPRPlan`).
6. **`kubepilot_simulate_what_if`** — Evaluate synthetic fault combinations (e.g., `cfs_throttled_pct=85` + `decoy_noise_oom=true`) against the unmodified deterministic rule engine.

### 2. Resources (`resources/list` & `resources/read`)
- `kubepilot://engine/metadata` — Read-only contract, frozen `internal/rules` Git tree hash, and closed 8-cause v1 catalog.
- `kubepilot://incidents/recent` — Compact JSON feed of recent incidents.

### 3. Prompts (`prompts/list` & `prompts/get`)
- `explain-incident` (`incident_id`) — Injects KubePilot's 5 anti-hallucination guardrails and grounded JSON context into the host assistant.
