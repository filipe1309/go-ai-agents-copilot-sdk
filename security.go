package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// errInvalidSignature is returned when a webhook signature fails verification.
var errInvalidSignature = errors.New("invalid signature")

// readAndRestoreBody reads r.Body fully, then restores it so handlers can decode
// JSON afterwards. Returns the raw bytes used for signature verification.
func readAndRestoreBody(r *http.Request, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = 1 << 20 // 1 MiB default
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit))
	if err != nil {
		return nil, err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

// verifyPagerDuty validates the X-PagerDuty-Signature header.
// Header format: "v1=<hex>,v1=<hex>" where each hex is HMAC-SHA256 of the raw body
// using one of the configured secrets.
// See: https://developer.pagerduty.com/docs/db0fa8c8984fc-overview#webhook-signatures
func verifyPagerDuty(r *http.Request, body []byte) error {
	secret := os.Getenv("PAGERDUTY_WEBHOOK_SECRET")
	if secret == "" {
		return nil // verification disabled
	}
	header := r.Header.Get("X-PagerDuty-Signature")
	if header == "" {
		return errInvalidSignature
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))

	for _, sig := range strings.Split(header, ",") {
		sig = strings.TrimSpace(sig)
		sig = strings.TrimPrefix(sig, "v1=")
		if hmac.Equal([]byte(sig), []byte(expected)) {
			return nil
		}
	}
	return errInvalidSignature
}

// verifyAlertmanager checks a shared bearer token. Alertmanager doesn't sign
// webhooks; deployments typically front it with an auth gateway or rely on a
// network boundary. We support a simple shared secret for direct exposure.
func verifyAlertmanager(r *http.Request) error {
	secret := os.Getenv("ALERTMANAGER_WEBHOOK_TOKEN")
	if secret == "" {
		return nil
	}
	got := r.Header.Get("Authorization")
	got = strings.TrimPrefix(got, "Bearer ")
	if !hmac.Equal([]byte(got), []byte(secret)) {
		return errInvalidSignature
	}
	return nil
}

// verifySlack validates Slack's X-Slack-Signature per
// https://api.slack.com/authentication/verifying-requests-from-slack.
func verifySlack(r *http.Request, body []byte) error {
	secret := os.Getenv("SLACK_SIGNING_SECRET")
	if secret == "" {
		return nil
	}
	timestamp := r.Header.Get("X-Slack-Request-Timestamp")
	signature := r.Header.Get("X-Slack-Signature")
	if timestamp == "" || signature == "" {
		return errInvalidSignature
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return errInvalidSignature
	}
	// Reject requests older than 5 minutes (replay protection).
	if time.Since(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		return errInvalidSignature
	}

	base := fmt.Sprintf("v0:%s:%s", timestamp, string(body))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(base))
	expected := "v0=" + hex.EncodeToString(mac.Sum(nil))

	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return errInvalidSignature
	}
	return nil
}

// withHandlerTimeout returns a child context derived from the parent (so server
// shutdown still propagates) with a bounded timeout for agent work.
func withHandlerTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, d)
}
