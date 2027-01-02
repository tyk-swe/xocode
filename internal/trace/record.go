package trace

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/secrets"
)

const (
	TracesDirName  = "traces"
	ActiveFileName = "trace.jsonl"
)

type Status string

const (
	StatusOK          Status = "ok"
	StatusError       Status = "error"
	StatusInterrupted Status = "interrupted"
)

type Level string

const (
	LevelDebug Level = "debug"
	LevelInfo  Level = "info"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
)

func defaultLevel(status Status) Level {
	switch status {
	case StatusError:
		return LevelError
	case StatusInterrupted:
		return LevelWarn
	default:
		return LevelInfo
	}
}

type Record struct {
	Name        string            `json:"name"`
	Kind        string            `json:"kind,omitempty"`
	StartTime   time.Time         `json:"startTime"`
	DurationMs  float64           `json:"durationMs"`
	WaitMs      float64           `json:"waitMs,omitempty"`
	Status      Status            `json:"status"`
	Level       Level             `json:"level"`
	ErrorCode   string            `json:"errorCode,omitempty"`
	Cause       string            `json:"cause,omitempty"`
	Streaming   bool              `json:"streaming,omitempty"`
	Interrupted bool              `json:"interrupted,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`
}

type Recorder interface {
	Record(Record)
}

type RecorderFunc func(Record)

func (f RecorderFunc) Record(r Record) { f(r) }

func TracesDir(homeDir string) string {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return ""
	}
	return filepath.Join(trimmed, "run", TracesDirName)
}

var (
	headerSecretPattern = regexp.MustCompile(`(?im)\b(authorization|proxy-authorization|x-api-key|api-key|x-auth-token|cookie|set-cookie)\s*([:=])\s*([^\r\n]+)`)
	basicAuthPattern    = regexp.MustCompile(`(?i)\bBasic[ \t]+[A-Za-z0-9+/=]{8,}`)
	querySecretPattern  = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|token|access_token|secret|auth|key)=)([^&\s"'` + "`" + `]+)`)
	unixUsersPattern    = regexp.MustCompile(`(/Users/)([^/\s"'` + "`" + `]+)`)
	unixHomePattern     = regexp.MustCompile(`(/home/)([^/\s"'` + "`" + `]+)`)
	windowsUsersPattern = regexp.MustCompile(`(?i)([A-Z]:\\Users\\)([^\\\s"'` + "`" + `]+)`)
)

func RedactText(text, homeDir string, extraLiterals []string) string {
	if text == "" {
		return ""
	}
	out := text

	for _, secret := range extraLiterals {
		if secret != "" && strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, "[REDACTED]")
		}
	}

	if matches := secrets.Detect(out); len(matches) > 0 {
		var b strings.Builder
		cursor := 0
		for _, m := range matches {
			if m.Start < cursor {
				continue
			}
			b.WriteString(out[cursor:m.Start])
			b.WriteString("[REDACTED]")
			cursor = m.End
		}
		b.WriteString(out[cursor:])
		out = b.String()
	}

	out = headerSecretPattern.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = basicAuthPattern.ReplaceAllString(out, "Basic [REDACTED]")
	out = querySecretPattern.ReplaceAllString(out, "${1}[REDACTED]")

	if userHome, err := os.UserHomeDir(); err == nil && userHome != "" && userHome != "/" && userHome != `\` {
		out = strings.ReplaceAll(out, userHome, "~")
		if trimmed := strings.TrimSpace(homeDir); trimmed != "" && strings.HasPrefix(trimmed, userHome) {
			rel := strings.TrimPrefix(trimmed, userHome)
			out = strings.ReplaceAll(out, trimmed, "~"+rel)
		}
	}

	out = unixUsersPattern.ReplaceAllString(out, "${1}<user>")
	out = unixHomePattern.ReplaceAllString(out, "${1}<user>")
	out = windowsUsersPattern.ReplaceAllString(out, "${1}<user>")
	return out
}

func RedactRecord(rec Record, homeDir string, extraLiterals []string) Record {
	out := rec
	out.Name = RedactText(rec.Name, homeDir, extraLiterals)
	out.ErrorCode = RedactText(rec.ErrorCode, homeDir, extraLiterals)
	out.Cause = RedactText(rec.Cause, homeDir, extraLiterals)
	if len(rec.Attributes) > 0 {
		attrs := make(map[string]string, len(rec.Attributes))
		for k, v := range rec.Attributes {
			if isSensitiveAttrKey(k) {
				attrs[k] = "[REDACTED]"
				continue
			}
			attrs[k] = RedactText(v, homeDir, extraLiterals)
		}
		out.Attributes = attrs
	}
	return out
}

func isSensitiveAttrKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, needle := range []string{"authorization", "token", "secret", "password", "cookie", "api_key", "apikey"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
