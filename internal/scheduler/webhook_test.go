package scheduler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider/mock"
	"github.com/tyk-swe/xocode/internal/secrets"
	"github.com/tyk-swe/xocode/internal/testkit"
)

func signSHA256(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWebhookScheduleSecurityFilteringRateLimitDedupeAndTemplating(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	secStore, err := secrets.New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs, WithSecretStore(secStore))
	sched.clock = func() time.Time { return now }

	rawSecret := "whsec_test_hmac_secret_value"
	created, err := sched.SaveTaskWithResult(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		Title:           "CI failure webhook",
		Prompt:          "fallback prompt",
		Enabled:         true,
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		Schedule: domain.ScheduledTaskSchedule{
			Type: domain.ScheduleTypeWebhook,
			Webhook: &domain.WebhookScheduleConfig{
				AllowedMethods: []string{"POST", "PUT"},
				HMAC: &domain.WebhookHMACConfig{
					Secret: rawSecret,
					Header: "X-Hub-Signature-256",
				},
				Filters: []domain.WebhookFilterRule{
					{Path: "action", Operator: "eq", Value: "completed"},
					{Path: "workflow_run.conclusion", Operator: "eq", Value: "failure"},
				},
				RateLimit: &domain.WebhookRateLimit{
					MaxRequests: 3,
					WindowSec:   60,
				},
				DedupeWindowSec: 30,
				DedupeKeyPath:   "workflow_run.id",
				PromptTemplate:  "Fix {{workflow_run.name}} on {{query.env}} header={{headers.x-event}} cookie={{headers.cookie}} sig={{headers.x-hub-signature-256}}",
			},
		},
	}, "")
	if err != nil {
		t.Fatalf("SaveTaskWithResult: %v", err)
	}
	task := created.Task
	if task.Schedule.Webhook == nil || task.Schedule.Webhook.HookID == "" || task.Schedule.Webhook.TokenHash == "" {
		t.Fatalf("missing generated webhook credentials: %+v", task.Schedule.Webhook)
	}
	if task.Schedule.Webhook.HMAC == nil || task.Schedule.Webhook.HMAC.Secret != "" || task.Schedule.Webhook.HMAC.SecretRef == "" {
		t.Fatalf("HMAC secret must be stored via SecretRef and cleared: %+v", task.Schedule.Webhook.HMAC)
	}
	rawJSON, _ := json.Marshal(task)
	if strings.Contains(string(rawJSON), rawSecret) {
		t.Fatal("raw HMAC secret leaked into serialized task")
	}

	parts := strings.Split(strings.TrimPrefix(created.WebhookPath, "/api/hooks/"), "/")
	if len(parts) != 2 {
		t.Fatalf("unexpected webhook path: %q", created.WebhookPath)
	}
	hookID, rawToken := parts[0], parts[1]
	if strings.Contains(string(rawJSON), rawToken) {
		t.Fatal("raw webhook token leaked into serialized task")
	}

	// Editing preserves hookId, tokenHash, and HMAC secretRef without returning a new path.
	edited, err := sched.SaveTaskWithResult(ctx, task, "")
	if err != nil {
		t.Fatalf("SaveTaskWithResult edit: %v", err)
	}
	if edited.WebhookPath != "" {
		t.Fatalf("expected empty webhook path on edit, got %q", edited.WebhookPath)
	}
	if edited.Task.Schedule.Webhook.HookID != hookID || edited.Task.Schedule.Webhook.TokenHash != task.Schedule.Webhook.TokenHash {
		t.Fatalf("edit mutated webhook credentials: %+v", edited.Task.Schedule.Webhook)
	}

	// 1. Unknown hook -> 404.
	if out := sched.HandleWebhook(ctx, WebhookInput{HookID: "whk_unknown", Token: rawToken, Method: http.MethodPost}); out.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unknown hook status = %d, want 404", out.HTTPStatus)
	}

	// 2. Wrong token -> 401, does not leak token.
	badTokenOut := sched.HandleWebhook(ctx, WebhookInput{HookID: hookID, Token: "wrong-token", Method: http.MethodPost})
	if badTokenOut.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", badTokenOut.HTTPStatus)
	}
	if strings.Contains(badTokenOut.Error, rawToken) || strings.Contains(badTokenOut.Error, "wrong-token") {
		t.Fatalf("error leaked token: %q", badTokenOut.Error)
	}

	// 3. Disallowed method -> 405.
	if out := sched.HandleWebhook(ctx, WebhookInput{HookID: hookID, Token: rawToken, Method: http.MethodGet}); out.HTTPStatus != http.StatusMethodNotAllowed {
		t.Fatalf("disallowed method status = %d, want 405", out.HTTPStatus)
	}

	// 4. Oversized body (> 1 MiB) -> 413 before HMAC or JSON parsing.
	if out := sched.HandleWebhook(ctx, WebhookInput{HookID: hookID, Token: rawToken, Method: http.MethodPost, BodyTooLarge: true}); out.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", out.HTTPStatus)
	}

	// 5. Invalid HMAC signature -> 401.
	body1 := []byte(`{"action":"completed","workflow_run":{"id":"run-1","name":"build","conclusion":"failure"}}`)
	badSigHeaders := http.Header{
		"Content-Type":        {"application/json"},
		"X-Hub-Signature-256": {"sha256=deadbeef"},
	}
	if out := sched.HandleWebhook(ctx, WebhookInput{HookID: hookID, Token: rawToken, Method: http.MethodPost, Headers: badSigHeaders, Body: body1}); out.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("bad HMAC status = %d, want 401", out.HTTPStatus)
	}

	// 6. Valid HMAC but filtered out (conclusion=success) -> 202 filtered, no run dispatched.
	filteredBody := []byte(`{"action":"completed","workflow_run":{"id":"run-ok","name":"build","conclusion":"success"}}`)
	filteredHeaders := http.Header{
		"Content-Type":        {"application/json"},
		"X-Hub-Signature-256": {signSHA256(rawSecret, filteredBody)},
	}
	filteredOut := sched.HandleWebhook(ctx, WebhookInput{HookID: hookID, Token: rawToken, Method: http.MethodPost, Headers: filteredHeaders, Body: filteredBody})
	if filteredOut.HTTPStatus != http.StatusAccepted || filteredOut.Status != domain.WebhookDeliveryFiltered || filteredOut.RunID != nil {
		t.Fatalf("filtered outcome = %+v, want 202 filtered without run", filteredOut)
	}

	// 7. Valid signed request matching filters -> 202 succeeded, rendered prompt strips Cookie & HMAC sig.
	h.Mock.EnqueueScript(mock.TurnScript{TextDeltas: []string{"investigated"}})
	goodHeaders := http.Header{
		"Content-Type":        {"application/json"},
		"X-Event":             {"workflow_run"},
		"Cookie":              {"session=supersecretcookie"},
		"X-Hub-Signature-256": {signSHA256(rawSecret, body1)},
	}
	goodOut := sched.HandleWebhook(ctx, WebhookInput{
		HookID:  hookID,
		Token:   rawToken,
		Method:  http.MethodPost,
		Headers: goodHeaders,
		Query:   url.Values{"env": {"prod"}},
		Body:    body1,
	})
	if goodOut.HTTPStatus != http.StatusAccepted || goodOut.Status != domain.WebhookDeliverySucceeded || goodOut.ThreadID == nil || goodOut.RunID == nil {
		t.Fatalf("valid webhook outcome = %+v, want 202 succeeded with thread and run", goodOut)
	}
	h.WaitForRun(*goodOut.ThreadID, *goodOut.RunID)
	proj, ok, err := h.Store.Projections().Get(ctx, *goodOut.ThreadID)
	if err != nil || !ok || len(proj.Messages) == 0 {
		t.Fatalf("expected dispatched message on thread %s: ok=%v err=%v", *goodOut.ThreadID, ok, err)
	}
	gotPrompt := proj.Messages[0].Text
	wantPrompt := "Fix build on prod header=workflow_run cookie= sig="
	if gotPrompt != wantPrompt {
		t.Fatalf("rendered prompt = %q, want %q", gotPrompt, wantPrompt)
	}

	// 8. Duplicate event within dedupe window -> 202 deduplicated, no new run.
	dupOut := sched.HandleWebhook(ctx, WebhookInput{
		HookID:  hookID,
		Token:   rawToken,
		Method:  http.MethodPost,
		Headers: goodHeaders,
		Query:   url.Values{"env": {"prod"}},
		Body:    body1,
	})
	if dupOut.HTTPStatus != http.StatusAccepted || dupOut.Status != domain.WebhookDeliveryDeduplicated || dupOut.RunID != nil {
		t.Fatalf("duplicate outcome = %+v, want 202 deduplicated", dupOut)
	}

	// 9. Fourth authenticated request within 60s window exceeds rate limit (max 3) -> 429.
	rateOut := sched.HandleWebhook(ctx, WebhookInput{
		HookID:  hookID,
		Token:   rawToken,
		Method:  http.MethodPost,
		Headers: goodHeaders,
		Body:    body1,
	})
	if rateOut.HTTPStatus != http.StatusTooManyRequests || rateOut.Status != domain.WebhookDeliveryRateLimited || rateOut.RetryAfter <= 0 {
		t.Fatalf("rate-limited outcome = %+v, want 429 rate_limited with RetryAfter", rateOut)
	}

	// 10. Delivery logs recorded all attempts and contain zero sensitive values.
	deliveries, err := sched.ListWebhookDeliveries(ctx, task.ID, 20)
	if err != nil {
		t.Fatalf("ListWebhookDeliveries: %v", err)
	}
	if len(deliveries) != 8 {
		t.Fatalf("expected 8 delivery records, got %d", len(deliveries))
	}
	deliveriesJSON, _ := json.Marshal(deliveries)
	for _, secretVal := range []string{rawToken, rawSecret, "supersecretcookie"} {
		if strings.Contains(string(deliveriesJSON), secretVal) {
			t.Fatalf("delivery logs leaked sensitive value %q", secretVal)
		}
	}
}

func TestWebhookScheduleRespectsGateScript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	h := testkit.NewScenarioHarness(t, testkit.WithDisableCheckpoints(true))
	sched := New(h.Store, &h.Engine.Threads, &h.Engine.Runs)

	created, err := sched.SaveTaskWithResult(ctx, domain.ScheduledTask{
		ProjectID:       h.Project.ID,
		Title:           "Gated webhook",
		Prompt:          "run gated task",
		GateScript:      "echo 'gate blocked' >&2; exit 1",
		Enabled:         true,
		RuntimeMode:     domain.RuntimeModeFullAccess,
		InteractionMode: domain.InteractionModeDefault,
		Schedule:        domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeWebhook},
	}, "")
	if err != nil {
		t.Fatalf("SaveTaskWithResult: %v", err)
	}
	parts := strings.Split(strings.TrimPrefix(created.WebhookPath, "/api/hooks/"), "/")
	out := sched.HandleWebhook(ctx, WebhookInput{
		HookID: parts[0],
		Token:  parts[1],
		Method: http.MethodPost,
	})
	if out.HTTPStatus != http.StatusAccepted || out.Status != domain.WebhookDeliverySkipped || !strings.Contains(out.Error, "gate blocked") {
		t.Fatalf("expected skipped delivery from GateScript, got %+v", out)
	}
}
