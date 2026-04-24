package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	copilot "github.com/github/copilot-sdk/go"
)

// StartHealthCheckCron runs proactive health checks at the given interval.
// The loop returns when ctx is cancelled.
func StartHealthCheckCron(ctx context.Context, client *copilot.Client, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runProactiveCheck(ctx, client)
		}
	}
}

func runProactiveCheck(parent context.Context, client *copilot.Client) {
	ctx, cancel := withHandlerTimeout(parent, agentRunTimeout)
	defer cancel()

	sessionID := fmt.Sprintf("healthcheck-%d", time.Now().Unix())

	session, err := createIncidentSession(ctx, client, sessionID)
	if err != nil {
		log.Printf("[CRON] create session failed: %v", err)
		return
	}
	defer func() { _ = session.Disconnect() }()

	response, err := session.SendAndWait(ctx, copilot.MessageOptions{
		Prompt: `Run a proactive health check across critical services:
1. Check error rates for the main services
2. Check p99 latency for each
3. Check Kafka consumer lag for payment processing topics
4. Flag anything anomalous with severity and recommended action`,
	})
	if err != nil {
		log.Printf("[CRON] agent failed: %v", err)
		return
	}

	content := extractAssistantContent(response)
	if content != "" {
		lower := strings.ToLower(content)
		if strings.Contains(lower, "anomal") ||
			strings.Contains(lower, "elevated") ||
			strings.Contains(lower, "degraded") {
			postToSlack("platform", "proactive-check", sessionID, content)
		}
	}

	if err := client.DeleteSession(ctx, sessionID); err != nil {
		log.Printf("[CRON] cleanup failed: %v", err)
	}
}
