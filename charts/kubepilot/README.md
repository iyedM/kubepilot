# KubePilot Helm Chart

Strictly **read-only**, self-hosted Kubernetes root-cause diagnosis platform, Web Console, Model Context Protocol (MCP) server, and `GenAIIncident` CRD Operator for GenAI and LLM inference workloads.

- **Zero Cluster Mutation:** Requests only `get`/`list`/`watch` RBAC on `pods`, `events`, `nodes`, and `persistentvolumeclaims` (plus status updates on `genaiincidents.kubepilot.io` when the optional operator loop is enabled).
- **Pod Security Standards (`PSS-Restricted`):** Runs as non-root `65532:65532`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault`, and drops `ALL` Linux capabilities.
- **Deterministic Multi-Signal Correlation (`< 0.5s`, 0 LLM calls):** Correlates OpenTelemetry `gen_ai.*` traces (`TTFT`/`TPOT`, zero prompt capture), Prometheus kernel & GPU metrics (cAdvisor CFS throttling, Linux PSI CPU contention, vLLM KV-cache saturation, NVIDIA DCGM throttling/XID faults), Kubernetes events, and OpenCost FinOps.

## Quickstart

```sh
helm repo add kubepilot https://iyedm.github.io/kubepilot
helm repo update

helm upgrade --install kubepilot kubepilot/kubepilot \
  --namespace kubepilot-system --create-namespace \
  --set targetNamespace=genai
```

Access the embedded Web Console and Streamable HTTP MCP endpoint (`/mcp`):

```sh
kubectl -n kubepilot-system port-forward svc/kubepilot 8090:8090
# Web Console: http://127.0.0.1:8090
# MCP Endpoint: http://127.0.0.1:8090/mcp
```

## Values Summary

| Parameter | Description | Default |
|-----------|-------------|---------|
| `replicaCount` | Number of `kubepilot-server` replicas | `1` |
| `image.repository` | Container image repository | `ghcr.io/iyedm/kubepilot` |
| `image.tag` | Container image tag | `"0.3.0"` |
| `targetNamespace` | Monitored GenAI workload namespace | `"genai"` |
| `observabilityNamespace` | Namespace hosting Prometheus and Tempo | `"observability"` |
| `prometheusURL` | Prometheus base URL | `"http://prometheus-server.observability.svc.cluster.local:80"` |
| `tempoURL` | Grafana Tempo base URL | `"http://tempo.observability.svc.cluster.local:3200"` |
| `openCostURL` | Optional OpenCost base URL for FinOps estimates | `""` |
| `webhookURL` | Optional Slack/Discord/Alertmanager webhook URL | `""` |
| `pollInterval` | Background diagnosis polling interval (`"0s"` disables) | `"60s"` |
| `operator.enabled` | Enable `GenAIIncident` CRD reconciliation loop | `false` |
| `persistence.enabled` | Enable crash-safe JSONL PVC persistence (`/data/incidents.jsonl`) | `false` |
| `persistence.size` | PVC storage request when persistence is enabled | `1Gi` |
| `service.port` | HTTP service port (UI, REST API, `/metrics`, `/mcp`) | `8090` |

## Companion `kubectl` Plugin (`why-slow`)

```sh
kubectl krew index add kubepilot https://github.com/iyedM/kubepilot.git
kubectl krew install kubepilot/why-slow
```
