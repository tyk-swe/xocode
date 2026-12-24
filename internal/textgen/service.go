package textgen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
)

type Feature string

const (
	FeatureThreadTitle Feature = "thread_title"
	FeaturePRGuide     Feature = "pr_guide"
	FeatureCommit      Feature = "commit"
	FeatureBranch      Feature = "branch"
	FeaturePRCopy      Feature = "pr_copy"
)

const (
	defaultOpenAIBaseURL     = "https://api.openai.com/v1"
	defaultAnthropicBaseURL  = "https://api.anthropic.com"
	defaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	defaultOllamaBaseURL     = "http://127.0.0.1:11434/v1"

	defaultOpenAIModel     = "gpt-4o-mini"
	defaultAnthropicModel  = "claude-haiku-4-5"
	defaultOpenRouterModel = "openai/gpt-4o-mini"

	anthropicVersionHeader = "2023-06-01"
	anthropicMaxTokens     = 2048
	maxHTTPResponseBytes   = 1 << 20
)

type ConfigProvider func() config.Config

type SecretResolver func(ctx context.Context, ref domain.SecretRef) (string, bool, error)

type Request struct {
	Feature            Feature
	Prompt             string
	FallbackInstanceID domain.ProviderInstanceID
	FallbackModel      string
}

type Service struct {
	config   ConfigProvider
	registry *provider.Registry
	http     *http.Client
	getenv   func(string) string
	secrets  SecretResolver
}

func New(
	cfg ConfigProvider,
	registry *provider.Registry,
	httpClient *http.Client,
	getenv func(string) string,
	secrets SecretResolver,
) *Service {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return &Service{
		config:   cfg,
		registry: registry,
		http:     httpClient,
		getenv:   getenv,
		secrets:  secrets,
	}
}

func (s *Service) currentConfig() config.TextGenerationConfig {
	if s == nil || s.config == nil {
		return config.TextGenerationConfig{}
	}
	return s.config().TextGeneration
}

func (s *Service) CanGenerate(instanceID domain.ProviderInstanceID) bool {
	if s == nil {
		return false
	}
	if s.currentConfig().IsConfigured() {
		return true
	}
	_, ok := s.fallbackGenerator(instanceID)
	return ok
}

func (s *Service) GenerateThreadTitle(ctx context.Context, instanceID domain.ProviderInstanceID, fallbackModel, prompt string) (string, error) {
	return s.Generate(ctx, Request{
		Feature:            FeatureThreadTitle,
		Prompt:             prompt,
		FallbackInstanceID: instanceID,
		FallbackModel:      fallbackModel,
	})
}

func (s *Service) Generate(ctx context.Context, req Request) (string, error) {
	if s == nil {
		return "", errors.New("text generation service is not configured")
	}
	tg := s.currentConfig()
	featureModel := tg.ModelFor(string(req.Feature))
	if tg.IsConfigured() {
		return s.generateHTTP(ctx, tg, featureModel, req.Prompt)
	}
	gen, ok := s.fallbackGenerator(req.FallbackInstanceID)
	if !ok {
		return "", fmt.Errorf("provider %s does not support text generation", req.FallbackInstanceID)
	}
	return gen.GenerateText(ctx, provider.TextRequest{
		Prompt: req.Prompt,
		Model:  cmp.Or(featureModel, req.FallbackModel),
	})
}

func (s *Service) fallbackGenerator(instanceID domain.ProviderInstanceID) (provider.TextGenerator, bool) {
	if s.registry == nil || instanceID == "" {
		return nil, false
	}
	adapter, ok := s.registry.Get(instanceID)
	if !ok {
		return nil, false
	}
	gen, ok := adapter.(provider.TextGenerator)
	return gen, ok
}

func (s *Service) generateHTTP(ctx context.Context, tg config.TextGenerationConfig, model, prompt string) (string, error) {
	p := tg.NormalizedProvider()
	apiKey, err := s.resolveAPIKey(ctx, tg, p)
	if err != nil {
		return "", err
	}
	resolvedModel := resolveHTTPModel(p, model)
	if resolvedModel == "" {
		return "", fmt.Errorf("text_generation: model is required for %s provider", p)
	}
	baseURL := resolveBaseURL(p, tg.BaseURL)
	if baseURL == "" {
		return "", fmt.Errorf("text_generation: base_url is required for %s provider", p)
	}
	if p == config.TextGenProviderAnthropic {
		return s.callAnthropic(ctx, baseURL, apiKey, resolvedModel, prompt)
	}
	return s.callOpenAICompatible(ctx, baseURL, apiKey, resolvedModel, prompt)
}

func (s *Service) resolveAPIKey(ctx context.Context, tg config.TextGenerationConfig, p string) (string, error) {
	if ref := domain.SecretRef(strings.TrimSpace(string(tg.APIKeyRef))); ref != "" {
		if s.secrets == nil {
			return "", fmt.Errorf("text_generation: secret store unavailable to resolve api_key_ref")
		}
		val, found, err := s.secrets(ctx, ref)
		if err != nil {
			return "", fmt.Errorf("text_generation: resolve api_key_ref: %w", err)
		}
		if !found || strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("text_generation: api_key_ref secret not found")
		}
		return strings.TrimSpace(val), nil
	}
	envName := strings.TrimSpace(tg.APIKeyEnv)
	if envName == "" {
		envName = defaultAPIKeyEnv(p)
	}
	if envName == "" {
		return "", nil
	}
	key := strings.TrimSpace(s.getenv(envName))
	if key == "" && apiKeyRequired(p) {
		return "", fmt.Errorf("text_generation: missing API key in environment variable %s", envName)
	}
	return key, nil
}

func defaultAPIKeyEnv(p string) string {
	switch p {
	case config.TextGenProviderOpenAI:
		return "OPENAI_API_KEY"
	case config.TextGenProviderAnthropic:
		return "ANTHROPIC_API_KEY"
	case config.TextGenProviderOpenRouter:
		return "OPENROUTER_API_KEY"
	default:
		return ""
	}
}

func apiKeyRequired(p string) bool {
	switch p {
	case config.TextGenProviderOpenAI, config.TextGenProviderAnthropic, config.TextGenProviderOpenRouter:
		return true
	default:
		return false
	}
}

func resolveBaseURL(p, configured string) string {
	if trimmed := strings.TrimRight(strings.TrimSpace(configured), "/"); trimmed != "" {
		return trimmed
	}
	switch p {
	case config.TextGenProviderOpenAI:
		return defaultOpenAIBaseURL
	case config.TextGenProviderAnthropic:
		return defaultAnthropicBaseURL
	case config.TextGenProviderOpenRouter:
		return defaultOpenRouterBaseURL
	case config.TextGenProviderOllama:
		return defaultOllamaBaseURL
	default:
		return ""
	}
}

func resolveHTTPModel(p, configured string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		return trimmed
	}
	switch p {
	case config.TextGenProviderOpenAI:
		return defaultOpenAIModel
	case config.TextGenProviderAnthropic:
		return defaultAnthropicModel
	case config.TextGenProviderOpenRouter:
		return defaultOpenRouterModel
	default:
		return ""
	}
}

func (s *Service) callOpenAICompatible(ctx context.Context, baseURL, apiKey, model, prompt string) (string, error) {
	payload := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("text_generation: encode request: %w", err)
	}
	endpoint := baseURL + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("text_generation: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	raw, err := s.doJSONRequest(req)
	if err != nil {
		return "", err
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("text_generation: decode response: %w", err)
	}
	if len(resp.Choices) == 0 {
		return "", errors.New("text_generation: empty choices in response")
	}
	return resp.Choices[0].Message.Content, nil
}

func (s *Service) callAnthropic(ctx context.Context, baseURL, apiKey, model, prompt string) (string, error) {
	payload := map[string]any{
		"model":      model,
		"max_tokens": anthropicMaxTokens,
		"messages": []map[string]string{
			{"role": "user", "content": prompt},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("text_generation: encode request: %w", err)
	}
	endpoint := baseURL + "/v1/messages"
	if strings.HasSuffix(baseURL, "/v1") {
		endpoint = baseURL + "/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("text_generation: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", anthropicVersionHeader)
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	raw, err := s.doJSONRequest(req)
	if err != nil {
		return "", err
	}
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("text_generation: decode response: %w", err)
	}
	var out strings.Builder
	for _, block := range resp.Content {
		if block.Type == "text" || block.Type == "" {
			out.WriteString(block.Text)
		}
	}
	if strings.TrimSpace(out.String()) == "" {
		return "", errors.New("text_generation: empty content in response")
	}
	return out.String(), nil
}

func (s *Service) doJSONRequest(req *http.Request) ([]byte, error) {
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("text_generation: http request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("text_generation: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := extractAPIError(raw)
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("text_generation: HTTP %d: %s", resp.StatusCode, msg)
	}
	return raw, nil
}

func extractAPIError(raw []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &parsed) == nil {
		if msg := strings.TrimSpace(parsed.Error.Message); msg != "" {
			return msg
		}
		if msg := strings.TrimSpace(parsed.Message); msg != "" {
			return msg
		}
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) > 200 {
		return trimmed[:200]
	}
	return trimmed
}
