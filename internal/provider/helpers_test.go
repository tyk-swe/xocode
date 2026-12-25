package provider

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestResolveEnvSliceAndMap(t *testing.T) {
	t.Parallel()

	resolved := map[string]string{
		"op://Dev/Anthropic/api_key": "sk-ant-resolved-secret-value",
		"op://Dev/OpenAI/api_key":    "sk-proj-resolved-secret-value",
	}
	reveal := func(_ context.Context, value string) (string, error) {
		if plain, ok := resolved[value]; ok {
			return plain, nil
		}
		return "", errors.New("1Password item not found")
	}

	inSlice := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_API_KEY=op://Dev/Anthropic/api_key",
		"PLAIN_VAR=hello",
	}
	gotSlice, err := ResolveEnvSlice(context.Background(), inSlice, reveal)
	if err != nil {
		t.Fatalf("ResolveEnvSlice: %v", err)
	}
	wantSlice := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_API_KEY=sk-ant-resolved-secret-value",
		"PLAIN_VAR=hello",
	}
	if !slices.Equal(gotSlice, wantSlice) {
		t.Fatalf("gotSlice = %v, want %v", gotSlice, wantSlice)
	}
	if inSlice[1] != "ANTHROPIC_API_KEY=op://Dev/Anthropic/api_key" {
		t.Fatalf("ResolveEnvSlice mutated input slice: %v", inSlice)
	}

	inMap := map[string]string{
		"OPENAI_API_KEY": "op://Dev/OpenAI/api_key",
		"NORMAL":         "value",
	}
	gotMap, err := ResolveEnvMap(context.Background(), inMap, reveal)
	if err != nil {
		t.Fatalf("ResolveEnvMap: %v", err)
	}
	if gotMap["OPENAI_API_KEY"] != "sk-proj-resolved-secret-value" || gotMap["NORMAL"] != "value" {
		t.Fatalf("gotMap = %v", gotMap)
	}
	if inMap["OPENAI_API_KEY"] != "op://Dev/OpenAI/api_key" {
		t.Fatalf("ResolveEnvMap mutated input map: %v", inMap)
	}

	_, err = ResolveEnvSlice(context.Background(), []string{
		"GOOD_KEY=op://Dev/Anthropic/api_key",
		"BROKEN_KEY=op://Dev/Missing/field",
	}, reveal)
	if err == nil {
		t.Fatal("expected error for broken op:// reference")
	}
	if !strings.Contains(err.Error(), "BROKEN_KEY") || !strings.Contains(err.Error(), "1Password item not found") {
		t.Fatalf("expected actionable error naming env var, got %q", err.Error())
	}
	if strings.Contains(err.Error(), "sk-ant-resolved-secret-value") {
		t.Fatalf("error must not leak resolved secrets: %q", err.Error())
	}
}
