package textgen

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestOpenAICompatibleHTTPRoutingAndPerFeatureModels(t *testing.T) {
	t.Parallel()

	var gotPath, gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = body.Model
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": "Short Thread Title"}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	var fallbackCalls atomic.Int32
	adapter := mock.New(mock.WithInstanceID("mock-main"))
	adapter.SetTextGenerator(func(context.Context, provider.TextRequest) (string, error) {
		fallbackCalls.Add(1)
		return "should-not-run", nil
	})
	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("Register: %v", err)
	}

	cfg := config.Config{
		TextGeneration: config.TextGenerationConfig{
			Provider:  config.TextGenProviderOpenAICompatible,
			BaseURL:   srv.URL + "/v1/",
			APIKeyEnv: "CUSTOM_TEXTGEN_KEY",
			Model:     "default-small",
			Models: config.TextGenerationModelsConfig{
				ThreadTitle: "title-mini",
				Commit:      "commit-mini",
			},
		},
	}
	svc := New(
		func() config.Config { return cfg },
		reg,
		srv.Client(),
		func(k string) string {
			if k == "CUSTOM_TEXTGEN_KEY" {
				return "secret-token-123"
			}
			return ""
		},
		nil,
	)

	reply, err := svc.Generate(context.Background(), Request{
		Feature:            FeatureThreadTitle,
		Prompt:             "name this thread",
		FallbackInstanceID: "mock-main",
		FallbackModel:      "flagship-model",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if reply != "Short Thread Title" {
		t.Fatalf("reply = %q, want %q", reply, "Short Thread Title")
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer secret-token-123" {
		t.Fatalf("auth = %q, want Bearer token", gotAuth)
	}
	if gotModel != "title-mini" {
		t.Fatalf("model = %q, want title-mini", gotModel)
	}
	if fallbackCalls.Load() != 0 {
		t.Fatalf("expected HTTP provider to bypass fallback adapter, got %d fallback calls", fallbackCalls.Load())
	}

	if _, err := svc.Generate(context.Background(), Request{
		Feature:            FeatureCommit,
		Prompt:             "write commit",
		FallbackInstanceID: "mock-main",
		FallbackModel:      "flagship-model",
	}); err != nil {
		t.Fatalf("Generate commit: %v", err)
	}
	if gotModel != "commit-mini" {
		t.Fatalf("commit model = %q, want commit-mini", gotModel)
	}

	if _, err := svc.Generate(context.Background(), Request{
		Feature:            FeatureBranch,
		Prompt:             "write branch",
		FallbackInstanceID: "mock-main",
		FallbackModel:      "flagship-model",
	}); err != nil {
		t.Fatalf("Generate branch: %v", err)
	}
	if gotModel != "default-small" {
		t.Fatalf("branch model = %q, want default-small", gotModel)
	}
}

func TestAnthropicHTTPRoutingWithSecretRef(t *testing.T) {
	t.Parallel()

	var gotPath, gotKey, gotVersion, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		var body struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = body.Model
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]string{
				{"type": "text", "text": `{"summary":"ok","sections":[]}`},
			},
		})
	}))
	t.Cleanup(srv.Close)

	cfg := config.Config{
		TextGeneration: config.TextGenerationConfig{
			Provider:  config.TextGenProviderAnthropic,
			BaseURL:   srv.URL,
			APIKeyRef: domain.SecretRef("op://vault/anthropic/key"),
			Models: config.TextGenerationModelsConfig{
				PRGuide: "claude-haiku-4-5",
			},
		},
	}
	svc := New(
		func() config.Config { return cfg },
		provider.NewRegistry(),
		srv.Client(),
		func(string) string { return "" },
		func(_ context.Context, ref domain.SecretRef) (string, bool, error) {
			if ref == "op://vault/anthropic/key" {
				return "ant-secret-key", true, nil
			}
			return "", false, nil
		},
	)

	reply, err := svc.Generate(context.Background(), Request{
		Feature: FeaturePRGuide,
		Prompt:  "review this diff",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.Contains(reply, `"summary":"ok"`) {
		t.Fatalf("unexpected reply: %q", reply)
	}
	if gotPath != "/v1/messages" {
		t.Fatalf("path = %q, want /v1/messages", gotPath)
	}
	if gotKey != "ant-secret-key" || gotVersion != anthropicVersionHeader {
		t.Fatalf("unexpected headers: key=%q version=%q", gotKey, gotVersion)
	}
	if gotModel != "claude-haiku-4-5" {
		t.Fatalf("model = %q, want claude-haiku-4-5", gotModel)
	}
}

func TestFallbackUsesProviderTextGeneratorAndFeatureOverride(t *testing.T) {
	t.Parallel()

	var seenModel string
	adapter := mock.New(mock.WithInstanceID("mock-acp"))
	adapter.SetTextGenerator(func(_ context.Context, req provider.TextRequest) (string, error) {
		seenModel = req.Model
		return "fallback reply", nil
	})
	plain := mock.New(mock.WithInstanceID("no-text"))

	reg := provider.NewRegistry()
	if err := reg.Register(adapter); err != nil {
		t.Fatalf("Register adapter: %v", err)
	}
	if err := reg.Register(struct{ provider.ProviderAdapter }{plain}); err != nil {
		t.Fatalf("Register plain: %v", err)
	}

	cfg := config.Config{
		TextGeneration: config.TextGenerationConfig{
			Models: config.TextGenerationModelsConfig{
				ThreadTitle: "lightweight-override",
			},
		},
	}
	svc := New(func() config.Config { return cfg }, reg, nil, nil, nil)

	if !svc.CanGenerate("mock-acp") {
		t.Fatal("expected CanGenerate=true for adapter implementing TextGenerator")
	}
	if svc.CanGenerate("no-text") {
		t.Fatal("expected CanGenerate=false for adapter without TextGenerator when HTTP provider is unconfigured")
	}

	reply, err := svc.Generate(context.Background(), Request{
		Feature:            FeatureThreadTitle,
		Prompt:             "title prompt",
		FallbackInstanceID: "mock-acp",
		FallbackModel:      "heavy-model",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if reply != "fallback reply" {
		t.Fatalf("reply = %q, want fallback reply", reply)
	}
	if seenModel != "lightweight-override" {
		t.Fatalf("model = %q, want lightweight-override", seenModel)
	}
}

func TestCopyGenerationCleaners(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		prompt := body.Messages[0].Content
		var out string
		switch {
		case strings.Contains(prompt, "Git commit message"):
			out = "```\nfeat: add dedicated HTTP textgen\n```"
		case strings.Contains(prompt, "Git branch name"):
			out = "`Feat/Add HTTP Textgen!`\nSome explanation"
		default:
			out = "```json\n{\"title\":\"feat: add textgen service\",\"body\":\"## Summary\\nRoutes titles through HTTP\"}\n```"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": out}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	cfg := config.Config{
		TextGeneration: config.TextGenerationConfig{
			Provider: config.TextGenProviderOllama,
			BaseURL:  srv.URL + "/v1",
			Model:    "llama3.2",
		},
	}
	svc := New(func() config.Config { return cfg }, provider.NewRegistry(), srv.Client(), nil, nil)

	msg, err := svc.GenerateCommitMessage(context.Background(), "diff --git a/a.go b/a.go", domain.ModelSelection{})
	if err != nil {
		t.Fatalf("GenerateCommitMessage: %v", err)
	}
	if msg != "feat: add dedicated HTTP textgen" {
		t.Fatalf("commit msg = %q", msg)
	}

	branch, err := svc.GenerateBranchName(context.Background(), "diff --git a/a.go b/a.go", domain.ModelSelection{})
	if err != nil {
		t.Fatalf("GenerateBranchName: %v", err)
	}
	if branch != "feat/add-http-textgen" {
		t.Fatalf("branch = %q, want feat/add-http-textgen", branch)
	}

	prCopy, err := svc.GeneratePRCopy(context.Background(), "diff --git a/a.go b/a.go", domain.ModelSelection{})
	if err != nil {
		t.Fatalf("GeneratePRCopy: %v", err)
	}
	if prCopy.Title != "feat: add textgen service" || !strings.Contains(prCopy.Body, "Routes titles through HTTP") {
		t.Fatalf("unexpected PR copy: %+v", prCopy)
	}
}
