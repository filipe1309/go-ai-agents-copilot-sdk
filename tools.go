package main

import (
	"fmt"

	copilot "github.com/github/copilot-sdk/go"
)

// QueryPrometheusParams are the params for the query_prometheus tool.
type QueryPrometheusParams struct {
	Query    string `json:"query" jsonschema:"PromQL query string"`
	Duration string `json:"duration,omitempty" jsonschema:"Time range (e.g. 5m, 1h). Default: 5m"`
}

// GetRunbookParams are the params for the get_runbook tool.
type GetRunbookParams struct {
	Service string `json:"service" jsonschema:"Service name to look up runbook for"`
}

// ScaleServiceParams are the params for the scale_service tool.
type ScaleServiceParams struct {
	Service  string `json:"service" jsonschema:"Kubernetes service/deployment name"`
	Replicas int    `json:"replicas" jsonschema:"Target replica count"`
}

// RollbackDeployParams are the params for the rollback_deploy tool.
type RollbackDeployParams struct {
	Service string `json:"service" jsonschema:"Service to rollback"`
	Version string `json:"version,omitempty" jsonschema:"Target version. If empty, rolls back to previous."`
}

// incidentTools returns the custom tool set for the Incident Commander agent.
func incidentTools() []copilot.Tool {
	queryPrometheus := copilot.DefineTool("query_prometheus",
		"Query Prometheus for metrics. Use for CPU, memory, error rates, latency percentiles, and Kafka consumer lag.",
		func(params QueryPrometheusParams, inv copilot.ToolInvocation) (any, error) {
			duration := params.Duration
			if duration == "" {
				duration = "5m"
			}
			result, err := prometheusQuery(params.Query, duration)
			if err != nil {
				return nil, fmt.Errorf("prometheus query failed: %w", err)
			}
			return result, nil
		})
	queryPrometheus.SkipPermission = true // read-only, auto-approve

	getRunbook := copilot.DefineTool("get_runbook",
		"Retrieve the incident runbook for a service from the knowledge base.",
		func(params GetRunbookParams, inv copilot.ToolInvocation) (any, error) {
			runbook, err := fetchRunbook(params.Service)
			if err != nil {
				return nil, err
			}
			return runbook, nil
		})
	getRunbook.SkipPermission = true

	scaleService := copilot.DefineTool("scale_service",
		"Scale a Kubernetes deployment. Requires engineer confirmation.",
		func(params ScaleServiceParams, inv copilot.ToolInvocation) (any, error) {
			if err := kubeScale(params.Service, params.Replicas); err != nil {
				return nil, err
			}
			return fmt.Sprintf("Scaled %s to %d replicas", params.Service, params.Replicas), nil
		})

	rollbackDeploy := copilot.DefineTool("rollback_deploy",
		"Rollback a service deployment via the CD pipeline. DESTRUCTIVE, requires confirmation.",
		func(params RollbackDeployParams, inv copilot.ToolInvocation) (any, error) {
			version, err := triggerRollback(params.Service, params.Version)
			if err != nil {
				return nil, err
			}
			return fmt.Sprintf("Rollback of %s to %s initiated", params.Service, version), nil
		})

	return []copilot.Tool{queryPrometheus, getRunbook, scaleService, rollbackDeploy}
}

// --- Tool backends (stubs). Replace with real integrations in production. ---

// prometheusQuery executes a PromQL query. Replace with a real Prometheus HTTP API call.
func prometheusQuery(query, duration string) (map[string]any, error) {
	return map[string]any{
		"query":    query,
		"duration": duration,
		"result": []map[string]any{
			{"metric": "http_request_errors_total", "value": 0.02},
			{"metric": "http_request_duration_p99", "value": "312ms"},
		},
	}, nil
}

// fetchRunbook looks up the runbook for a service. Replace with your KB integration.
func fetchRunbook(service string) (string, error) {
	return fmt.Sprintf(`# Runbook: %s

1. Check error rate and p99 latency in Grafana.
2. Inspect recent deploys in the CD pipeline.
3. If errors > 5%%, scale up and consider rollback.
4. Notify #incidents with summary and timeline.`, service), nil
}

// kubeScale scales a Kubernetes deployment. Replace with client-go calls.
func kubeScale(service string, replicas int) error {
	// e.g. use k8s.io/client-go to patch a Deployment's replicas.
	_ = service
	_ = replicas
	return nil
}

// triggerRollback triggers a rollback through the CD pipeline and returns the target version.
func triggerRollback(service, version string) (string, error) {
	if version == "" {
		version = "previous"
	}
	return version, nil
}
