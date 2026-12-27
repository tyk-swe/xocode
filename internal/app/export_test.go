package app

import "time"

func SetMCPOAuthTTLForTest(a *App, d time.Duration) {
	a.mcpOAuth.mu.Lock()
	a.mcpOAuth.ttl = d
	a.mcpOAuth.mu.Unlock()
}

func WriteRedactedDoctorBundleForTest(report DoctorReport, homeDir string, secretLiterals []string) (TriageBundle, error) {
	redact := func(s string) string {
		return redactTriageTextWithLiterals(s, homeDir, secretLiterals)
	}
	summary := TriageDiagnosticSummary{
		GeneratedAt:  time.Now().UTC(),
		BuildInfo:    normalizeTriageBuildInfo(TriageBuildInfo{}),
		Doctor:       redactDoctorReport(report, redact),
		RecentErrors: []TriageErrorSummary{},
	}
	return writeTriageBundle(summary)
}
