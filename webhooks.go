package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	copilot "github.com/github/copilot-sdk/go"
)

// agentRunTimeout caps how long a single agent turn can run before we abort.
const agentRunTimeout = 5 * time.Minute

// --- PagerDuty webhook --------------------------------------------------------

// PagerDutyWebhook is the subset of the PagerDuty webhook payload we care about.
type PagerDutyWebhook struct {
	Event struct {
		EventType string `json:"event_type"`
		Data      struct {
			ID      string `json:"id"`
			Title   string `json:"title"`
			Service struct {
				Name string `json:"name"`
			} `json:"service"`
			Urgency string `json:"urgency"`
		} `json:"data"`
	} `json:"event"`
}

func handlePagerDutyWebhook(ctx context.Context, client *copilot.Client, w http.ResponseWriter, r *http.Request) {
	body, err := readAndRestoreBody(r, 1<<20)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := verifyPagerDuty(r, body); err != nil {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	var webhook PagerDutyWebhook
	if err := json.Unmarshal(body, &webhook); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if webhook.Event.EventType != "incident.triggered" {
		w.WriteHeader(http.StatusOK)
		return
	}

	data := webhook.Event.Data
	sessionID := fmt.Sprintf("incident-%s", sanitizeSessionID(data.ID))

	prompt := fmt.Sprintf(
		`A new incident has been triggered:
- **Incident**: %s
- **Service**: %s
- **Urgency**: %s
- **ID**: %s

Please:
1. Query Prometheus for the current health of service "%s" (error rate, p99 latency, CPU, memory)
2. Fetch the runbook for this service
3. Provide an initial triage summary with likely root cause and recommended actions`,
		data.Title, data.Service.Name, data.Urgency, data.ID, data.Service.Name,
	)

	// PagerDuty expects a fast ack. Do the heavy lifting asynchronously.
	go runIncidentAsync(ctx, client, sessionID, prompt, data.Service.Name, data.ID)

	w.WriteHeader(http.StatusAccepted)
}

// --- Alertmanager webhook -----------------------------------------------------

// AlertmanagerWebhook is the payload Prometheus Alertmanager sends.
type AlertmanagerWebhook struct {
	Status   string `json:"status"`
	Receiver string `json:"receiver"`
	Alerts   []struct {
		Status      string            `json:"status"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    string            `json:"startsAt"`
		Fingerprint string            `json:"fingerprint"`
	} `json:"alerts"`
}

func handleAlertmanagerWebhook(ctx context.Context, client *copilot.Client, w http.ResponseWriter, r *http.Request) {
	if err := verifyAlertmanager(r); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var payload AlertmanagerWebhook
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if payload.Status != "firing" || len(payload.Alerts) == 0 {
		w.WriteHeader(http.StatusOK)
		return
	}

	alert := payload.Alerts[0]
	alertName := alert.Labels["alertname"]
	service := alert.Labels["service"]
	anchor := alert.Fingerprint
	if anchor == "" {
		anchor = alert.StartsAt
	}
	sessionID := fmt.Sprintf("alert-%s-%s",
		sanitizeSessionID(service), sanitizeSessionID(anchor))

	var summary strings.Builder
	fmt.Fprintf(&summary, "Alert firing: %s on service %s\n", alertName, service)
	for k, v := range alert.Annotations {
		fmt.Fprintf(&summary, "- %s: %s\n", k, v)
	}
	prompt := fmt.Sprintf(`%s
Please triage this alert: query Prometheus for the service health, fetch the runbook and suggest next steps.`,
		summary.String())

	go runIncidentAsync(ctx, client, sessionID, prompt, service, alertName)

	w.WriteHeader(http.StatusAccepted)
}

// runIncidentAsync runs one full agent turn in its own goroutine. It creates
// the session, runs it with a bounded timeout, posts the reply to Slack and
// cleans up the session handle.
func runIncidentAsync(parent context.Context, client *copilot.Client, sessionID, prompt, service, incidentID string) {
	ctx, cancel := withHandlerTimeout(parent, agentRunTimeout)
	defer cancel()

	session, err := createIncidentSession(ctx, client, sessionID)
	if err != nil {
		log.Printf("[INCIDENT] create session failed: %v", err)
		return
	}
	defer func() { _ = session.Disconnect() }()

	response, err := session.SendAndWait(ctx, copilot.MessageOptions{Prompt: prompt})
	if err != nil {
		log.Printf("[INCIDENT] agent failed: %v", err)
		return
	}

	content := extractAssistantContent(response)
	if content == "" {
		log.Printf("[INCIDENT] no assistant reply for %s", sessionID)
		return
	}
	postToSlack(service, incidentID, sessionID, content)
}

// --- Direct HTTP API ----------------------------------------------------------

// IncidentRequest is the body accepted by POST /api/incident.
type IncidentRequest struct {
	SessionID string `json:"session_id,omitempty"`
	Service   string `json:"service"`
	Title     string `json:"title"`
	Prompt    string `json:"prompt,omitempty"`
}

// IncidentResponse is returned by POST /api/incident.
type IncidentResponse struct {
	SessionID string `json:"session_id"`
	Reply     string `json:"reply"`
}

func handleIncident(parent context.Context, client *copilot.Client, w http.ResponseWriter, r *http.Request) {
	if err := requireAPIKey(r); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var req IncidentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := withHandlerTimeout(joinContexts(parent, r.Context()), agentRunTimeout)
	defer cancel()

	sessionID := sanitizeSessionID(req.SessionID)
	if sessionID == "" {
		sessionID = fmt.Sprintf("incident-%s-%d",
			sanitizeSessionID(req.Service), time.Now().UnixNano())
	}

	prompt := req.Prompt
	if prompt == "" {
		prompt = fmt.Sprintf("Triage incident %q for service %s.", req.Title, req.Service)
	}

	session, err := createIncidentSession(ctx, client, sessionID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer func() { _ = session.Disconnect() }()

	response, err := session.SendAndWait(ctx, copilot.MessageOptions{Prompt: prompt})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(IncidentResponse{
		SessionID: sessionID,
		Reply:     extractAssistantContent(response),
	})
}

// MessageRequest is the body accepted by POST /api/incident/{sessionID}/message.
type MessageRequest struct {
	Prompt string `json:"prompt"`
}

func handleMessage(parent context.Context, client *copilot.Client, w http.ResponseWriter, r *http.Request) {
	if err := requireAPIKey(r); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	sessionID := sanitizeSessionID(r.PathValue("sessionID"))
	if sessionID == "" {
		http.Error(w, "missing sessionID", http.StatusBadRequest)
		return
	}

	var req MessageRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := withHandlerTimeout(joinContexts(parent, r.Context()), agentRunTimeout)
	defer cancel()

	session, err := client.ResumeSession(ctx, sessionID, &copilot.ResumeSessionConfig{
		OnPermissionRequest: incidentPermissionHandler(),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	defer func() { _ = session.Disconnect() }()

	response, err := session.SendAndWait(ctx, copilot.MessageOptions{Prompt: req.Prompt})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		http.Error(w, err.Error(), status)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(IncidentResponse{
		SessionID: sessionID,
		Reply:     extractAssistantContent(response),
	})
}
