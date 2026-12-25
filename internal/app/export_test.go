package app

import "time"

func SetMCPOAuthTTLForTest(a *App, d time.Duration) {
	a.mcpOAuth.mu.Lock()
	a.mcpOAuth.ttl = d
	a.mcpOAuth.mu.Unlock()
}
