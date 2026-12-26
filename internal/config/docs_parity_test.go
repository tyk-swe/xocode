package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
)

var internalConfigFields = map[string]struct{}{
	"environment_id":    {},
	"environment_label": {},
	"pairing_tokens":    {},
	"peers":             {},
}

func docMentionsConfigKey(doc, key string) bool {
	quoted := regexp.QuoteMeta(key)
	patterns := []string{
		`\[+` + quoted + `(?:\.|\])`,
		"`" + quoted + `(?:` + "`" + `|\.)`,
		`(?m)^(?:#\s*)?` + quoted + `\s*=`,
	}
	for _, p := range patterns {
		if regexp.MustCompile(p).MatchString(doc) {
			return true
		}
	}
	return false
}

func checkConfigDocsParity(cfgType reflect.Type, doc string) []string {
	var errs []string
	for field := range cfgType.Fields() {
		tag := field.Tag.Get("toml")
		if tag == "" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		if _, ignored := internalConfigFields[name]; ignored {
			continue
		}
		if !docMentionsConfigKey(doc, name) {
			errs = append(errs, fmt.Sprintf("config TOML section/key %q is not documented in docs/user/configuration.md", name))
		}
	}
	return errs
}

func TestConfigDocsParity(t *testing.T) {
	t.Parallel()

	docPath := filepath.Join("..", "..", "docs", "user", "configuration.md")
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(data)

	if errs := checkConfigDocsParity(reflect.TypeFor[config.Config](), doc); len(errs) > 0 {
		t.Fatalf("config documentation parity errors:\n%s", strings.Join(errs, "\n"))
	}

	t.Run("fails cleanly on simulated undocumented config section", func(t *testing.T) {
		t.Parallel()
		type simulatedConfig struct {
			UndocumentedSection string `toml:"undocumented_section,omitempty"`
		}
		errs := checkConfigDocsParity(reflect.TypeFor[simulatedConfig](), doc)
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), "undocumented_section") {
			t.Fatalf("expected undocumented config error for undocumented_section, got: %v", errs)
		}
	})
}
