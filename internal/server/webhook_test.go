package server_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/app"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/scheduler"
	"github.com/tyk-swe/xocode/internal/server"
)

func TestServerLocalWebhookRouteAuthStrippingAndDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	workspace := t.TempDir()

	mockAdapter := mock.New(mock.WithInstanceID("claude"))
	srv, err := server.Start(ctx, home, app.WithExtraAdapters(mockAdapter))
	if err != nil {
		t.Fatalf("server.Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	proj, _, err := srv.App.EnsureProject(ctx, workspace)
	if err != nil {
		t.Fatalf("EnsureProject: %v", err)
	}

	hmacSecret := "whsec_live_server_secret"
	created, err := srv.App.Schedule(ctx, scheduler.Request{
		Action: "create",
		Target: domain.WorkspaceTarget{ProjectID: proj.ID},
		Edit: scheduler.Edit{
			Title:  "Deploy Hook",
			Prompt: "Deploy {{payload.ref}} cookie={{headers.cookie}}",
			Schedule: &domain.ScheduledTaskSchedule{
				Type: domain.ScheduleTypeWebhook,
				Webhook: &domain.WebhookScheduleConfig{
					AllowedMethods: []string{"GET", "POST", "PUT", "PATCH"},
					HMAC: &domain.WebhookHMACConfig{
						Secret: hmacSecret,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Schedule create: %v", err)
	}
	if created.Task == nil || !strings.HasPrefix(created.WebhookURL, "http://127.0.0.1:") || !strings.Contains(created.WebhookURL, "/api/hooks/") {
		t.Fatalf("unexpected webhook URL: %+v", created)
	}

	client := &http.Client{}
	ep := srv.Endpoint()
	baseURL := fmt.Sprintf("%s://%s", ep.Scheme, net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)))

	// RPC endpoints still require bearer token auth.
	rpcReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/status", nil)
	rpcResp, err := client.Do(rpcReq)
	if err != nil {
		t.Fatalf("rpc status: %v", err)
	}
	_ = rpcResp.Body.Close()
	if rpcResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated RPC route, got %d", rpcResp.StatusCode)
	}

	// Unsupported HTTP method DELETE returns 405.
	delReq, _ := http.NewRequestWithContext(ctx, http.MethodDelete, created.WebhookURL, nil)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatalf("webhook DELETE: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for DELETE on webhook route, got %d", delResp.StatusCode)
	}

	// Oversized body (> 1 MiB) returns 413 without bearer token.
	oversized := bytes.Repeat([]byte("a"), scheduler.MaxWebhookBodyBytes+1)
	bigReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, created.WebhookURL, bytes.NewReader(oversized))
	bigResp, err := client.Do(bigReq)
	if err != nil {
		t.Fatalf("webhook oversized POST: %v", err)
	}
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >1 MiB body, got %d", bigResp.StatusCode)
	}

	// Valid signed POST without bearer token, with Cookie header that must be stripped.
	mockAdapter.EnqueueScript(mock.TurnScript{TextDeltas: []string{"deployed"}})
	payload := []byte(`{"ref":"refs/heads/main"}`)
	mac := hmac.New(sha256.New, []byte(hmacSecret))
	_, _ = mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, created.WebhookURL, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", "sid=must_not_pass")
	req.Header.Set("X-Hub-Signature-256", sig)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("webhook POST: %v", err)
	}
	var outcome scheduler.WebhookOutcome
	if err := json.NewDecoder(resp.Body).Decode(&outcome); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode webhook response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || outcome.Status != domain.WebhookDeliverySucceeded || outcome.ThreadID == nil {
		t.Fatalf("webhook POST outcome = (%d, %+v), want 202 succeeded", resp.StatusCode, outcome)
	}

	projThread, ok, err := srv.App.GetThread(ctx, *outcome.ThreadID)
	if err != nil || !ok || len(projThread.Messages) == 0 {
		t.Fatalf("GetThread: ok=%v err=%v messages=%d", ok, err, len(projThread.Messages))
	}
	if projThread.Messages[0].Text != "Deploy refs/heads/main cookie=" {
		t.Fatalf("unexpected rendered prompt: %q", projThread.Messages[0].Text)
	}

	// Inspect deliveries via App.Schedule("deliveries").
	delivRes, err := srv.App.Schedule(ctx, scheduler.Request{
		Action: "deliveries",
		ID:     created.Task.ID,
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("Schedule deliveries: %v", err)
	}
	if len(delivRes.Deliveries) < 2 {
		t.Fatalf("expected at least 2 deliveries (413 + 202), got %d", len(delivRes.Deliveries))
	}
	if delivRes.Deliveries[0].Status != domain.WebhookDeliverySucceeded {
		t.Fatalf("latest delivery status = %q, want succeeded", delivRes.Deliveries[0].Status)
	}
}
