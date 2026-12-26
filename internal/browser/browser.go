package browser

import (
	"fmt"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
)

func ValidateURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return "", fmt.Errorf("browser URL must not be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil {
		return "", fmt.Errorf("invalid browser URL %q", rawURL)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("refusing to open non-http(s) URL scheme %q", parsed.Scheme)
	}
	return parsed.String(), nil
}

func OpenURL(rawURL string) error {
	validated, err := ValidateURL(rawURL)
	if err != nil {
		return err
	}
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
		args = []string{validated}
	case "windows":
		name = "rundll32"
		args = []string{"url.dll,FileProtocolHandler", validated}
	default:
		name = "xdg-open"
		args = []string{validated}
	}
	if _, err := exec.LookPath(name); err != nil {
		return err
	}
	return exec.Command(name, args...).Start()
}
