package scheduler

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

const (
	MaxWebhookBodyBytes         = 1 << 20
	DefaultWebhookHMACHeader    = "X-Hub-Signature-256"
	DefaultWebhookRateWindowSec = 60
	DefaultWebhookHMACMaxAgeSec = 300
)

var (
	supportedWebhookMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch}
	webhookTemplatePattern  = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)
)

type SecretStore interface {
	Put(ctx context.Context, value string) (domain.SecretRef, error)
	Get(ctx context.Context, ref domain.SecretRef) (string, bool, error)
	Delete(ref domain.SecretRef) error
}

func WithSecretStore(st SecretStore) Option {
	return func(s *Scheduler) { s.secrets = st }
}

type SaveTaskResult struct {
	Task        domain.ScheduledTask
	WebhookPath string
}

type WebhookInput struct {
	HookID       string
	Token        string
	Method       string
	Headers      http.Header
	Query        url.Values
	Body         []byte
	BodyTooLarge bool
}

type WebhookOutcome struct {
	HTTPStatus int                          `json:"-"`
	RetryAfter int                          `json:"-"`
	DeliveryID domain.WebhookDeliveryID     `json:"deliveryId,omitempty"`
	Status     domain.WebhookDeliveryStatus `json:"status"`
	Error      string                       `json:"error,omitempty"`
	ThreadID   *domain.ThreadID             `json:"threadId,omitempty"`
	RunID      *domain.RunID                `json:"runId,omitempty"`
}

func (s *Scheduler) SetWebhookBaseURL(baseURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webhookBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
}

func (s *Scheduler) WebhookBaseURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.webhookBaseURL
}

func WebhookURLForPath(baseURL, webhookPath string) string {
	if webhookPath == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return webhookPath
	}
	return base + webhookPath
}

func HashWebhookToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func generateWebhookCredentials() (hookID, rawToken, tokenHash string, err error) {
	hookBytes := make([]byte, 12)
	if _, err := rand.Read(hookBytes); err != nil {
		return "", "", "", fmt.Errorf("generate webhook hook id: %w", err)
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", "", "", fmt.Errorf("generate webhook token: %w", err)
	}
	hookID = "whk_" + hex.EncodeToString(hookBytes)
	rawToken = base64.RawURLEncoding.EncodeToString(tokenBytes)
	return hookID, rawToken, HashWebhookToken(rawToken), nil
}

func normalizeAndValidateWebhookConfig(cfg *domain.WebhookScheduleConfig) (*domain.WebhookScheduleConfig, error) {
	out := &domain.WebhookScheduleConfig{}
	if cfg != nil {
		*out = *cfg
		if len(cfg.AllowedMethods) > 0 {
			out.AllowedMethods = slices.Clone(cfg.AllowedMethods)
		}
		if len(cfg.Filters) > 0 {
			out.Filters = slices.Clone(cfg.Filters)
		}
		if cfg.RateLimit != nil {
			rl := *cfg.RateLimit
			out.RateLimit = &rl
		}
		if cfg.HMAC != nil {
			hm := *cfg.HMAC
			out.HMAC = &hm
		}
	}

	if len(out.AllowedMethods) == 0 {
		out.AllowedMethods = []string{http.MethodPost}
	} else {
		methods := make([]string, 0, len(out.AllowedMethods))
		for _, m := range out.AllowedMethods {
			upper := strings.ToUpper(strings.TrimSpace(m))
			if upper == "" {
				continue
			}
			if !slices.Contains(supportedWebhookMethods, upper) {
				return nil, fmt.Errorf("unsupported webhook method %q (expected GET, POST, PUT, or PATCH)", m)
			}
			if !slices.Contains(methods, upper) {
				methods = append(methods, upper)
			}
		}
		if len(methods) == 0 {
			return nil, fmt.Errorf("webhook allowedMethods must include at least one of GET, POST, PUT, PATCH")
		}
		out.AllowedMethods = methods
	}

	for i, f := range out.Filters {
		path := strings.TrimSpace(f.Path)
		if path == "" {
			return nil, fmt.Errorf("webhook filter[%d] requires a non-empty path", i)
		}
		op := strings.ToLower(strings.TrimSpace(f.Operator))
		if op == "" {
			op = "eq"
		}
		switch op {
		case "eq", "neq", "contains", "prefix", "suffix", "exists", "in":
		default:
			return nil, fmt.Errorf("webhook filter[%d] has unsupported operator %q", i, f.Operator)
		}
		out.Filters[i] = domain.WebhookFilterRule{
			Path:     path,
			Operator: op,
			Value:    f.Value,
		}
	}

	if out.RateLimit != nil {
		if out.RateLimit.MaxRequests < 0 {
			return nil, fmt.Errorf("webhook rateLimit.maxRequests must be >= 0")
		}
		if out.RateLimit.WindowSec < 0 {
			return nil, fmt.Errorf("webhook rateLimit.windowSec must be >= 0")
		}
		if out.RateLimit.MaxRequests > 0 && out.RateLimit.WindowSec == 0 {
			out.RateLimit.WindowSec = DefaultWebhookRateWindowSec
		}
	}

	if out.DedupeWindowSec < 0 {
		return nil, fmt.Errorf("webhook dedupeWindowSec must be >= 0")
	}
	out.DedupeKeyPath = strings.TrimSpace(out.DedupeKeyPath)

	if out.HMAC != nil {
		alg := strings.ToLower(strings.TrimSpace(out.HMAC.Algorithm))
		if alg == "" {
			alg = "sha256"
		}
		if alg != "sha256" && alg != "sha1" {
			return nil, fmt.Errorf("unsupported webhook HMAC algorithm %q (expected sha256 or sha1)", out.HMAC.Algorithm)
		}
		out.HMAC.Algorithm = alg
		out.HMAC.Header = cmp.Or(strings.TrimSpace(out.HMAC.Header), DefaultWebhookHMACHeader)
		out.HMAC.TimestampHeader = strings.TrimSpace(out.HMAC.TimestampHeader)
		if out.HMAC.MaxAgeSec < 0 {
			return nil, fmt.Errorf("webhook hmac.maxAgeSec must be >= 0")
		}
	}

	return out, nil
}

func (s *Scheduler) prepareWebhookConfigForSave(
	ctx context.Context,
	existing *domain.WebhookScheduleConfig,
	incoming *domain.WebhookScheduleConfig,
) (*domain.WebhookScheduleConfig, string, error) {
	cfg, err := normalizeAndValidateWebhookConfig(incoming)
	if err != nil {
		return nil, "", err
	}

	var webhookPath string
	if existing != nil && existing.HookID != "" && existing.TokenHash != "" {
		cfg.HookID = existing.HookID
		cfg.TokenHash = existing.TokenHash
		if cfg.HMAC != nil && cfg.HMAC.SecretRef == "" && cfg.HMAC.Secret == "" && existing.HMAC != nil {
			cfg.HMAC.SecretRef = existing.HMAC.SecretRef
		}
	} else {
		hookID, rawToken, tokenHash, err := generateWebhookCredentials()
		if err != nil {
			return nil, "", err
		}
		cfg.HookID = hookID
		cfg.TokenHash = tokenHash
		webhookPath = fmt.Sprintf("/api/hooks/%s/%s", hookID, rawToken)
	}

	if cfg.HMAC != nil && strings.TrimSpace(cfg.HMAC.Secret) != "" {
		if s.secrets == nil {
			return nil, "", fmt.Errorf("webhook HMAC secret storage is unavailable")
		}
		ref, err := s.secrets.Put(ctx, cfg.HMAC.Secret)
		if err != nil {
			return nil, "", fmt.Errorf("store webhook HMAC secret: %w", err)
		}
		cfg.HMAC.SecretRef = ref
		cfg.HMAC.Secret = ""
	}

	return cfg, webhookPath, nil
}

func (s *Scheduler) ListWebhookDeliveries(ctx context.Context, taskID domain.ScheduledTaskID, limit int) ([]domain.WebhookDelivery, error) {
	return s.store.WebhookDeliveries().ListByTask(ctx, taskID, limit)
}

func (s *Scheduler) HandleWebhook(ctx context.Context, in WebhookInput) WebhookOutcome {
	now := s.clock().UTC()
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	hookID := strings.TrimSpace(in.HookID)

	task, found, err := s.store.ScheduledTasks().GetByHookID(ctx, hookID)
	if err != nil {
		return WebhookOutcome{
			HTTPStatus: http.StatusInternalServerError,
			Status:     domain.WebhookDeliveryFailed,
			Error:      "failed to look up webhook schedule",
		}
	}
	if !found || task.Schedule.Type != domain.ScheduleTypeWebhook || task.Schedule.Webhook == nil {
		return WebhookOutcome{
			HTTPStatus: http.StatusNotFound,
			Status:     domain.WebhookDeliveryRejected,
			Error:      "webhook not found",
		}
	}
	cfg := task.Schedule.Webhook

	record := func(status domain.WebhookDeliveryStatus, httpStatus int, filterMatched *bool, dedupeKey, errMsg string, threadID *domain.ThreadID, runID *domain.RunID) WebhookOutcome {
		delivery := domain.WebhookDelivery{
			ID:            domain.NewWebhookDeliveryID(),
			TaskID:        task.ID,
			HookID:        cfg.HookID,
			Method:        method,
			Status:        status,
			HTTPStatus:    httpStatus,
			FilterMatched: filterMatched,
			DedupeKey:     dedupeKey,
			Error:         errMsg,
			ThreadID:      threadID,
			RunID:         runID,
			ReceivedAt:    now,
		}
		_ = s.store.WebhookDeliveries().Record(context.WithoutCancel(ctx), delivery, store.DefaultWebhookDeliveryRetention)
		return WebhookOutcome{
			HTTPStatus: httpStatus,
			DeliveryID: delivery.ID,
			Status:     status,
			Error:      errMsg,
			ThreadID:   threadID,
			RunID:      runID,
		}
	}

	gotHash := HashWebhookToken(in.Token)
	if in.Token == "" || subtle.ConstantTimeCompare([]byte(gotHash), []byte(cfg.TokenHash)) != 1 {
		out := record(domain.WebhookDeliveryRejected, http.StatusUnauthorized, nil, "", "invalid webhook token", nil, nil)
		out.Error = "unauthorized"
		return out
	}

	if !task.Enabled {
		return record(domain.WebhookDeliveryRejected, http.StatusConflict, nil, "", "webhook schedule is disabled", nil, nil)
	}

	allowedMethods := cfg.AllowedMethods
	if len(allowedMethods) == 0 {
		allowedMethods = []string{http.MethodPost}
	}
	if !slices.Contains(allowedMethods, method) {
		return record(domain.WebhookDeliveryRejected, http.StatusMethodNotAllowed, nil, "", fmt.Sprintf("HTTP method %s is not allowed", method), nil, nil)
	}

	if in.BodyTooLarge || len(in.Body) > MaxWebhookBodyBytes {
		return record(domain.WebhookDeliveryRejected, http.StatusRequestEntityTooLarge, nil, "", "request body exceeds 1 MiB limit", nil, nil)
	}

	if cfg.HMAC != nil && cfg.HMAC.SecretRef != "" {
		if err := s.verifyWebhookHMAC(ctx, cfg.HMAC, in.Headers, in.Body, now); err != nil {
			return record(domain.WebhookDeliveryRejected, http.StatusUnauthorized, nil, "", err.Error(), nil, nil)
		}
	}

	if cfg.RateLimit != nil && cfg.RateLimit.MaxRequests > 0 {
		windowSec := cfg.RateLimit.WindowSec
		if windowSec <= 0 {
			windowSec = DefaultWebhookRateWindowSec
		}
		if allowed, retryAfter := s.allowWebhookRate(cfg.HookID, cfg.RateLimit.MaxRequests, time.Duration(windowSec)*time.Second, now); !allowed {
			out := record(domain.WebhookDeliveryRateLimited, http.StatusTooManyRequests, nil, "", "rate limit exceeded", nil, nil)
			out.RetryAfter = retryAfter
			return out
		}
	}

	var hmacHeader string
	if cfg.HMAC != nil {
		hmacHeader = cfg.HMAC.Header
	}
	safeHeaders := sanitizeWebhookHeaders(in.Headers, hmacHeader)

	payload, hasPayload, parseErr := parseWebhookPayload(in.Headers.Get("Content-Type"), in.Body)
	if parseErr != nil {
		return record(domain.WebhookDeliveryRejected, http.StatusBadRequest, nil, "", parseErr.Error(), nil, nil)
	}

	if len(cfg.Filters) > 0 {
		matched, reason := evaluateWebhookFilters(cfg.Filters, method, safeHeaders, in.Query, payload, hasPayload)
		if !matched {
			m := false
			return record(domain.WebhookDeliveryFiltered, http.StatusAccepted, &m, "", reason, nil, nil)
		}
	}
	matched := true

	var dedupeKey string
	if cfg.DedupeWindowSec > 0 {
		dedupeKey = computeWebhookDedupeKey(cfg.DedupeKeyPath, method, safeHeaders, in.Query, payload, hasPayload, in.Body)
		if s.isWebhookDuplicate(cfg.HookID, dedupeKey, time.Duration(cfg.DedupeWindowSec)*time.Second, now) {
			return record(domain.WebhookDeliveryDeduplicated, http.StatusAccepted, &matched, dedupeKey, "duplicate event within deduplication window", nil, nil)
		}
	}

	tmpl := cmp.Or(strings.TrimSpace(cfg.PromptTemplate), task.Prompt)
	rendered := renderWebhookPrompt(tmpl, task.Prompt, cfg.HookID, method, safeHeaders, in.Query, payload, hasPayload, in.Body)

	settled, runErr := s.executeWithPrompt(ctx, task.ID, rendered, func(current domain.ScheduledTask, _ time.Time) error {
		if !current.Enabled {
			return fmt.Errorf("webhook schedule is disabled")
		}
		return nil
	}, false)

	if errors.Is(runErr, errTaskRunning) {
		return record(domain.WebhookDeliveryDeduplicated, http.StatusConflict, &matched, dedupeKey, "scheduled task is already running", nil, nil)
	}
	if settled.LastRunStatus == domain.ScheduledTaskStatusSkipped {
		return record(domain.WebhookDeliverySkipped, http.StatusAccepted, &matched, dedupeKey, settled.LastRunError, nil, nil)
	}
	if runErr != nil {
		return record(domain.WebhookDeliveryFailed, http.StatusInternalServerError, &matched, dedupeKey, runErr.Error(), settled.ActiveThreadID, settled.ActiveRunID)
	}
	return record(domain.WebhookDeliverySucceeded, http.StatusAccepted, &matched, dedupeKey, "", settled.ActiveThreadID, settled.ActiveRunID)
}

func (s *Scheduler) verifyWebhookHMAC(ctx context.Context, cfg *domain.WebhookHMACConfig, headers http.Header, body []byte, now time.Time) error {
	if s.secrets == nil {
		return fmt.Errorf("HMAC verification failed: secret store unavailable")
	}
	secret, ok, err := s.secrets.Get(ctx, cfg.SecretRef)
	if err != nil || !ok || secret == "" {
		return fmt.Errorf("HMAC verification failed: secret unavailable")
	}
	headerName := cmp.Or(strings.TrimSpace(cfg.Header), DefaultWebhookHMACHeader)
	rawSig := strings.TrimSpace(headers.Get(headerName))
	if rawSig == "" {
		return fmt.Errorf("missing HMAC signature header")
	}

	var tsValue string
	if cfg.TimestampHeader != "" {
		tsValue = strings.TrimSpace(headers.Get(cfg.TimestampHeader))
		if tsValue == "" {
			return fmt.Errorf("missing HMAC timestamp header")
		}
		ts, err := parseWebhookTimestamp(tsValue)
		if err != nil {
			return fmt.Errorf("invalid HMAC timestamp header")
		}
		maxAge := cfg.MaxAgeSec
		if maxAge <= 0 {
			maxAge = DefaultWebhookHMACMaxAgeSec
		}
		skew := now.Sub(ts)
		if skew < 0 {
			skew = -skew
		}
		if skew > time.Duration(maxAge)*time.Second {
			return fmt.Errorf("HMAC timestamp outside allowed window")
		}
	}

	alg := strings.ToLower(strings.TrimSpace(cfg.Algorithm))
	if alg == "" {
		alg = "sha256"
	}
	var hashFn func() hash.Hash
	defaultPrefix := "sha256="
	switch alg {
	case "sha256":
		hashFn = sha256.New
		defaultPrefix = "sha256="
	case "sha1":
		hashFn = sha1.New
		defaultPrefix = "sha1="
	default:
		return fmt.Errorf("unsupported HMAC algorithm")
	}

	sigHex := rawSig
	if cfg.Prefix != "" {
		trimmed, ok := strings.CutPrefix(sigHex, cfg.Prefix)
		if !ok {
			return fmt.Errorf("invalid HMAC signature")
		}
		sigHex = trimmed
	} else {
		sigHex = strings.TrimPrefix(sigHex, defaultPrefix)
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(sigHex))
	if err != nil || len(sigBytes) == 0 {
		return fmt.Errorf("invalid HMAC signature")
	}

	mac := hmac.New(hashFn, []byte(secret))
	_, _ = mac.Write(body)
	if hmac.Equal(sigBytes, mac.Sum(nil)) {
		return nil
	}

	if tsValue != "" {
		tsMac := hmac.New(hashFn, []byte(secret))
		_, _ = tsMac.Write([]byte(tsValue))
		_, _ = tsMac.Write([]byte("."))
		_, _ = tsMac.Write(body)
		if hmac.Equal(sigBytes, tsMac.Sum(nil)) {
			return nil
		}
	}

	return fmt.Errorf("invalid HMAC signature")
}

func parseWebhookTimestamp(raw string) (time.Time, error) {
	if unix, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(unix, 0).UTC(), nil
	}
	return time.Parse(time.RFC3339, raw)
}

func (s *Scheduler) allowWebhookRate(hookID string, maxRequests int, window time.Duration, now time.Time) (bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := now.Add(-window)
	entries := s.webhookRates[hookID]
	kept := entries[:0]
	for _, ts := range entries {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= maxRequests {
		s.webhookRates[hookID] = kept
		wait := kept[0].Add(window).Sub(now)
		retryAfter := max(int(math.Ceil(wait.Seconds())), 1)
		return false, retryAfter
	}
	s.webhookRates[hookID] = append(kept, now)
	return true, 0
}

func (s *Scheduler) isWebhookDuplicate(hookID, key string, window time.Duration, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := s.webhookDedupe[hookID]
	if seen == nil {
		seen = map[string]time.Time{}
		s.webhookDedupe[hookID] = seen
	}
	cutoff := now.Add(-window)
	for k, ts := range seen {
		if !ts.After(cutoff) {
			delete(seen, k)
		}
	}
	if ts, ok := seen[key]; ok && ts.After(cutoff) {
		return true
	}
	seen[key] = now
	return false
}

func (s *Scheduler) clearWebhookState(hookID string) {
	if hookID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.webhookRates, hookID)
	delete(s.webhookDedupe, hookID)
}

func sanitizeWebhookHeaders(headers http.Header, hmacHeader string) map[string]string {
	out := make(map[string]string, len(headers))
	skipHMAC := strings.ToLower(strings.TrimSpace(hmacHeader))
	for k, vals := range headers {
		lower := strings.ToLower(k)
		if lower == "cookie" || lower == "authorization" || lower == "proxy-authorization" {
			continue
		}
		if skipHMAC != "" && lower == skipHMAC {
			continue
		}
		if len(vals) > 0 {
			out[lower] = vals[0]
		}
	}
	return out
}

func parseWebhookPayload(contentType string, body []byte) (any, bool, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, false, nil
	}
	isJSONContentType := strings.Contains(strings.ToLower(contentType), "application/json")
	looksJSON := trimmed[0] == '{' || trimmed[0] == '['
	if !isJSONContentType && !looksJSON {
		return nil, false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		if isJSONContentType {
			return nil, false, fmt.Errorf("invalid JSON payload")
		}
		return nil, false, nil
	}
	return val, true, nil
}

func evaluateWebhookFilters(
	rules []domain.WebhookFilterRule,
	method string,
	headers map[string]string,
	query url.Values,
	payload any,
	hasPayload bool,
) (bool, string) {
	for _, rule := range rules {
		val, found := resolveWebhookValue(rule.Path, method, headers, query, payload, hasPayload)
		op := cmp.Or(strings.ToLower(strings.TrimSpace(rule.Operator)), "eq")
		if !matchWebhookFilter(op, val, found, rule.Value) {
			return false, fmt.Sprintf("filter %s %s %q did not match", rule.Path, op, rule.Value)
		}
	}
	return true, ""
}

func matchWebhookFilter(op, actual string, found bool, expected string) bool {
	switch op {
	case "exists":
		return found && actual != ""
	case "eq":
		return found && actual == expected
	case "neq":
		return !found || actual != expected
	case "contains":
		return found && strings.Contains(actual, expected)
	case "prefix":
		return found && strings.HasPrefix(actual, expected)
	case "suffix":
		return found && strings.HasSuffix(actual, expected)
	case "in":
		if !found {
			return false
		}
		for part := range strings.SplitSeq(expected, ",") {
			if actual == strings.TrimSpace(part) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func resolveWebhookValue(
	path, method string,
	headers map[string]string,
	query url.Values,
	payload any,
	hasPayload bool,
) (string, bool) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", false
	}
	if p == "method" {
		return method, true
	}
	if name, ok := strings.CutPrefix(p, "header."); ok {
		v, exists := headers[strings.ToLower(strings.TrimSpace(name))]
		return v, exists
	}
	if name, ok := strings.CutPrefix(p, "headers."); ok {
		v, exists := headers[strings.ToLower(strings.TrimSpace(name))]
		return v, exists
	}
	if name, ok := strings.CutPrefix(p, "query."); ok {
		name = strings.TrimSpace(name)
		if !query.Has(name) {
			return "", false
		}
		return query.Get(name), true
	}
	if sub, ok := strings.CutPrefix(p, "payload."); ok {
		if !hasPayload {
			return "", false
		}
		return lookupJSONPath(payload, sub)
	}
	if !hasPayload {
		return "", false
	}
	return lookupJSONPath(payload, p)
}

func lookupJSONPath(root any, path string) (string, bool) {
	current := root
	for segment := range strings.SplitSeq(path, ".") {
		switch node := current.(type) {
		case map[string]any:
			next, ok := node[segment]
			if !ok {
				return "", false
			}
			current = next
		case []any:
			idx, err := strconv.Atoi(segment)
			if err != nil || idx < 0 || idx >= len(node) {
				return "", false
			}
			current = node[idx]
		default:
			return "", false
		}
	}
	return stringifyJSONValue(current), true
}

func stringifyJSONValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

func computeWebhookDedupeKey(
	keyPath, method string,
	headers map[string]string,
	query url.Values,
	payload any,
	hasPayload bool,
	body []byte,
) string {
	if keyPath != "" {
		if val, ok := resolveWebhookValue(keyPath, method, headers, query, payload, hasPayload); ok && val != "" {
			sum := sha256.Sum256([]byte("path:" + keyPath + "\x00" + val))
			return hex.EncodeToString(sum[:16])
		}
	}
	h := sha256.New()
	_, _ = h.Write([]byte(method))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(body)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func renderWebhookPrompt(
	tmpl, basePrompt, hookID, method string,
	headers map[string]string,
	query url.Values,
	payload any,
	hasPayload bool,
	body []byte,
) string {
	return webhookTemplatePattern.ReplaceAllStringFunc(tmpl, func(match string) string {
		sub := webhookTemplatePattern.FindStringSubmatch(match)
		if len(sub) < 2 {
			return ""
		}
		key := strings.TrimSpace(sub[1])
		switch key {
		case "prompt":
			return basePrompt
		case "hookId":
			return hookID
		case "method":
			return method
		case "body":
			return string(body)
		case "payload":
			if !hasPayload {
				return ""
			}
			return stringifyJSONValue(payload)
		default:
			val, _ := resolveWebhookValue(key, method, headers, query, payload, hasPayload)
			return val
		}
	})
}
