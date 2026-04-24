package main

import (
	"context"
	"fmt"
	"log"
	"os"

	copilot "github.com/github/copilot-sdk/go"
)

// incidentPermissionHandler enforces what the agent is allowed to do.
// Default policy: deny anything not explicitly approved.
func incidentPermissionHandler() copilot.PermissionHandlerFunc {
	return func(req copilot.PermissionRequest, inv copilot.PermissionInvocation) (copilot.PermissionRequestResult, error) {
		switch req.Kind {
		case copilot.PermissionRequestKindShell:
			cmd := ""
			if req.FullCommandText != nil {
				cmd = *req.FullCommandText
			}
			log.Printf("[PERMISSION DENIED] shell blocked: %q (session=%s)", cmd, inv.SessionID)
			return copilot.PermissionRequestResult{
				Kind: copilot.PermissionRequestResultKindDeniedByRules,
			}, nil

		case copilot.PermissionRequestKindCustomTool:
			toolName := ""
			if req.ToolName != nil {
				toolName = *req.ToolName
			}
			toolCallID := ""
			if req.ToolCallID != nil {
				toolCallID = *req.ToolCallID
			}

			switch toolName {
			case "query_prometheus", "get_runbook":
				return copilot.PermissionRequestResult{
					Kind: copilot.PermissionRequestResultKindApproved,
				}, nil
			case "scale_service", "rollback_deploy":
				log.Printf("[AUDIT] destructive tool approved: tool=%s call=%s session=%s",
					toolName, toolCallID, inv.SessionID)
				return copilot.PermissionRequestResult{
					Kind: copilot.PermissionRequestResultKindApproved,
				}, nil
			default:
				log.Printf("[PERMISSION DENIED] unknown custom tool: %s (session=%s)",
					toolName, inv.SessionID)
				return copilot.PermissionRequestResult{
					Kind: copilot.PermissionRequestResultKindDeniedByRules,
				}, nil
			}
		}

		// Default-deny: write, read, mcp, url, memory, hook and anything unknown.
		log.Printf("[PERMISSION DENIED] kind=%s (session=%s)", req.Kind, inv.SessionID)
		return copilot.PermissionRequestResult{
			Kind: copilot.PermissionRequestResultKindDeniedByRules,
		}, nil
	}
}

// incidentHooks wires RAG, auditing and error-handling hooks for the agent.
func incidentHooks() *copilot.SessionHooks {
	return &copilot.SessionHooks{
		// RAG: enrich each user prompt with similar past incidents.
		OnUserPromptSubmitted: func(input copilot.UserPromptSubmittedHookInput, inv copilot.HookInvocation) (*copilot.UserPromptSubmittedHookOutput, error) {
			ragCtx, err := ragSearch(input.Prompt)
			if err != nil || ragCtx == "" {
				if err != nil {
					log.Printf("[RAG] search failed (non-fatal): %v", err)
				}
				return &copilot.UserPromptSubmittedHookOutput{
					ModifiedPrompt: input.Prompt,
				}, nil
			}
			enriched := fmt.Sprintf(
				"%s\n\n<past_incidents>\n%s\n</past_incidents>",
				input.Prompt, ragCtx,
			)
			return &copilot.UserPromptSubmittedHookOutput{
				ModifiedPrompt: enriched,
			}, nil
		},

		// Audit: log every tool execution.
		OnPostToolUse: func(input copilot.PostToolUseHookInput, inv copilot.HookInvocation) (*copilot.PostToolUseHookOutput, error) {
			log.Printf("[TOOL] %s completed (session=%s)", input.ToolName, inv.SessionID)
			return &copilot.PostToolUseHookOutput{}, nil
		},

		// Errors: auto-retry on transient failures.
		OnErrorOccurred: func(input copilot.ErrorOccurredHookInput, inv copilot.HookInvocation) (*copilot.ErrorOccurredHookOutput, error) {
			log.Printf("[ERROR] %s in context %s (recoverable=%v)",
				input.Error, input.ErrorContext, input.Recoverable)
			return &copilot.ErrorOccurredHookOutput{
				ErrorHandling: "retry",
			}, nil
		},
	}
}

// ragSearch consults a vector DB for similar past incidents. When RAG_ENABLED
// is unset the hook becomes a no-op so logs don't contain a synthetic entry.
// Replace the body with your real vector search (pgvector, Pinecone, Weaviate…).
func ragSearch(query string) (string, error) {
	if os.Getenv("RAG_ENABLED") == "" {
		return "", nil
	}
	_ = query
	return "Incidente similar (INC-2024-0312): spike de latência p99 causado por exaustão do connection pool. Resolvido escalando para 8 réplicas e reiniciando pods.", nil
}

// createIncidentSession builds a fully-wired session for the Incident Commander agent.
// The caller is responsible for calling (*copilot.Session).Disconnect when done.
func createIncidentSession(ctx context.Context, client *copilot.Client, sessionID string) (*copilot.Session, error) {
	return client.CreateSession(ctx, &copilot.SessionConfig{
		SessionID: sessionID,
		Model:     "gpt-4.1",
		Streaming: true,
		Tools:     incidentTools(),
		Hooks:     incidentHooks(),
		SystemMessage: &copilot.SystemMessageConfig{
			Mode: "customize",
			Sections: map[string]copilot.SectionOverride{
				copilot.SectionIdentity: {
					Action:  copilot.SectionActionReplace,
					Content: "You are an Incident Commander assistant. You help on-call engineers diagnose and resolve production incidents.",
				},
				copilot.SectionCodeChangeRules: {Action: copilot.SectionActionRemove},
				copilot.SectionGuidelines: {
					Action: copilot.SectionActionAppend,
					Content: `
* Always check metrics before suggesting a remediation.
* Never execute a rollback without explicit engineer confirmation.
* Log every destructive action.`,
				},
			},
			Content: "Focus on incident triage, diagnosis, and remediation for a microservices platform.",
		},
		OnPermissionRequest: incidentPermissionHandler(),
		InfiniteSessions: &copilot.InfiniteSessionConfig{
			Enabled:                       copilot.Bool(true),
			BackgroundCompactionThreshold: copilot.Float64(0.80),
		},
	})
}

// extractAssistantContent returns the assistant reply text, handling the nil
// SessionEvent case returned by SendAndWait when no assistant message arrived.
func extractAssistantContent(ev *copilot.SessionEvent) string {
	if ev == nil {
		return ""
	}
	if d, ok := ev.Data.(*copilot.AssistantMessageData); ok {
		return d.Content
	}
	return ""
}
