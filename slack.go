package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"sync"
	"time"

	copilot "github.com/github/copilot-sdk/go"
)

// threadSessionTTL controls how long thread→session mappings live in memory.
const threadSessionTTL = 24 * time.Hour

// threadMapping is a cached Slack-thread → Copilot-session mapping.
type threadMapping struct {
	sessionID string
	expiresAt time.Time
}

// threadSessionStore is a TTL-aware map replacing the previously unbounded sync.Map.
type threadSessionStore struct {
	mu sync.Mutex
	m  map[string]threadMapping
}

func newThreadSessionStore() *threadSessionStore {
	return &threadSessionStore{m: make(map[string]threadMapping)}
}

func (s *threadSessionStore) Set(thread, session string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[thread] = threadMapping{sessionID: session, expiresAt: time.Now().Add(ttl)}
}

func (s *threadSessionStore) Get(thread string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[thread]
	if !ok {
		return "", false
	}
	if time.Now().After(v.expiresAt) {
		delete(s.m, thread)
		return "", false
	}
	return v.sessionID, true
}

func (s *threadSessionStore) Reap() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, v := range s.m {
		if now.After(v.expiresAt) {
			delete(s.m, k)
		}
	}
}

// StartReaper cleans up expired mappings until ctx is cancelled.
func (s *threadSessionStore) StartReaper(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Reap()
			}
		}
	}()
}

// threadSessions is the singleton mapping used across the Slack integration.
var threadSessions = newThreadSessionStore()

// --- Slack events -------------------------------------------------------------

// SlackEvent is the subset of the Slack Events API we care about.
type SlackEvent struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Event     struct {
		Type     string `json:"type"`
		SubType  string `json:"subtype"`
		BotID    string `json:"bot_id"`
		Text     string `json:"text"`
		Channel  string `json:"channel"`
		ThreadTS string `json:"thread_ts"`
		TS       string `json:"ts"`
		User     string `json:"user"`
	} `json:"event"`
}

// botMentionRE strips a leading Slack user mention like "<@U12345> ".
var botMentionRE = regexp.MustCompile(`^<@[A-Z0-9]+>\s*`)

func handleSlackEvent(parent context.Context, client *copilot.Client, w http.ResponseWriter, r *http.Request) {
	body, err := readAndRestoreBody(r, 1<<20)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := verifySlack(r, body); err != nil {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	var event SlackEvent
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// URL verification handshake.
	if event.Type == "url_verification" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": event.Challenge})
		return
	}

	// Only react to user-generated messages / app mentions. Ignore bots and edits.
	inner := event.Event
	if inner.BotID != "" || inner.SubType != "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if inner.Type != "app_mention" && inner.Type != "message" {
		w.WriteHeader(http.StatusOK)
		return
	}

	threadTS := inner.ThreadTS
	if threadTS == "" {
		threadTS = inner.TS
	}

	message := stripBotMention(inner.Text)
	if message == "" {
		w.WriteHeader(http.StatusOK)
		return
	}

	sessionID, ok := threadSessions.Get(threadTS)
	if !ok {
		w.WriteHeader(http.StatusOK)
		return
	}

	// Ack Slack fast; continue work asynchronously.
	go func() {
		ctx, cancel := withHandlerTimeout(parent, agentRunTimeout)
		defer cancel()

		session, err := client.ResumeSession(ctx, sessionID, &copilot.ResumeSessionConfig{
			OnPermissionRequest: incidentPermissionHandler(),
		})
		if err != nil {
			log.Printf("[SLACK] resume session %s failed: %v", sessionID, err)
			return
		}
		defer func() { _ = session.Disconnect() }()

		response, err := session.SendAndWait(ctx, copilot.MessageOptions{
			Prompt: fmt.Sprintf("[Engineer %s]: %s", inner.User, message),
		})
		if err != nil {
			log.Printf("[SLACK] agent failed: %v", err)
			return
		}
		if content := extractAssistantContent(response); content != "" {
			postToSlackThread(inner.Channel, threadTS, content)
		}
	}()

	w.WriteHeader(http.StatusOK)
}

// stripBotMention removes a leading Slack user mention and trims the remainder.
func stripBotMention(text string) string {
	return stringTrim(botMentionRE.ReplaceAllString(text, ""))
}

// --- Slack outbound -----------------------------------------------------------

// postToSlack sends the agent's initial triage to the incidents channel and
// associates the Slack thread with the agent session for follow-ups.
func postToSlack(service, incidentID, sessionID, content string) {
	channel := getenvDefault("SLACK_INCIDENTS_CHANNEL", "incidents")
	header := fmt.Sprintf(":rotating_light: *Incident triage — %s / %s*", service, incidentID)
	ts, err := slackPost(channel, "", fmt.Sprintf("%s\n%s", header, content))
	if err != nil {
		log.Printf("[SLACK] post failed: %v", err)
		return
	}
	if ts != "" {
		threadSessions.Set(ts, sessionID, threadSessionTTL)
	}
}

// postToSlackThread replies to an existing Slack thread.
func postToSlackThread(channel, threadTS, content string) {
	if _, err := slackPost(channel, threadTS, content); err != nil {
		log.Printf("[SLACK] thread post failed: %v", err)
	}
}

// slackPost posts a message using Slack's chat.postMessage API.
// Returns the message timestamp (ts) that can be used as a thread anchor.
// If SLACK_BOT_TOKEN is not configured the message is only logged locally.
func slackPost(channel, threadTS, text string) (string, error) {
	token := os.Getenv("SLACK_BOT_TOKEN")
	if token == "" {
		log.Printf("[SLACK:dry-run] channel=%s thread=%s text=%s", channel, threadTS, text)
		return fmt.Sprintf("dry-%d", time.Now().UnixNano()), nil
	}

	body := map[string]any{
		"channel": channel,
		"text":    text,
	}
	if threadTS != "" {
		body["thread_ts"] = threadTS
	}
	buf, _ := json.Marshal(body)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://slack.com/api/chat.postMessage", bytes.NewReader(buf))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var decoded struct {
		OK    bool   `json:"ok"`
		TS    string `json:"ts"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return "", err
	}
	if !decoded.OK {
		return "", fmt.Errorf("slack api error: %s", decoded.Error)
	}
	return decoded.TS, nil
}

// --- misc helpers -------------------------------------------------------------

func getenvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// requireAPIKey gates the direct HTTP API. When API_AUTH_TOKEN is unset the
// gate is disabled (useful for local dev).
func requireAPIKey(r *http.Request) error {
	secret := os.Getenv("API_AUTH_TOKEN")
	if secret == "" {
		return nil
	}
	got := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(got) <= len(prefix) || got[:len(prefix)] != prefix {
		return errInvalidSignature
	}
	if !hmac.Equal([]byte(got[len(prefix):]), []byte(secret)) {
		return errInvalidSignature
	}
	return nil
}

// sessionIDSafe matches characters permitted in SDK session identifiers.
var sessionIDSafe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// sanitizeSessionID replaces anything outside [A-Za-z0-9_.-] with '-'.
func sanitizeSessionID(s string) string {
	return sessionIDSafe.ReplaceAllString(s, "-")
}

// joinContexts returns a context that is Done when either parent is Done.
func joinContexts(a, b context.Context) context.Context {
	ctx, cancel := context.WithCancel(a)
	go func() {
		select {
		case <-b.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx
}

// stringTrim is a tiny helper kept local to avoid importing strings twice.
func stringTrim(s string) string {
	// Unicode-safe trimming for typical Slack whitespace.
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 {
		c := s[len(s)-1]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}
