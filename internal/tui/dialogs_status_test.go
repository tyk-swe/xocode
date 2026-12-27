package tui

import (
	"errors"
	"strings"
	"testing"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
)

func TestStatusDialogShowsPeerEnvironmentsSection(t *testing.T) {
	t.Parallel()

	envHTTP := domain.NewEnvironmentID()
	envSSH := domain.NewEnvironmentID()
	fb := newFakeBackend()
	fb.peerLinks = []domain.PeerLink{
		{
			Name:          "buildbox",
			EnvironmentID: envHTTP,
			Transport:     domain.PeerLinkTransportHTTP,
			ActiveURL:     "https://10.0.0.5:7420",
			GrantedScope:  config.PairingScopeOperate,
			Status:        domain.PeerLinkStatusConnected,
		},
		{
			Name:          "devbox",
			EnvironmentID: envSSH,
			Transport:     domain.PeerLinkTransportSSH,
			SSHTarget:     "devbox-ssh",
			ActiveURL:     "ssh://devbox-ssh",
			GrantedScope:  config.PairingScopeReadOnly,
			Status:        domain.PeerLinkStatusUnreachable,
		},
	}

	m := NewModel(fb)
	m, _ = m.openStatus()

	cmd := m.loadPeerLinksCmd()
	if cmd == nil {
		t.Fatalf("expected non-nil loadPeerLinksCmd")
	}
	msg := cmd()
	updated, _ := m.Update(msg)
	m = updated.(Model)

	rendered := strings.Join(statusBody(m, 120), "\n")
	for _, want := range []string{
		"Peer environments",
		"buildbox",
		"connected",
		"https://10.0.0.5:7420",
		"operate",
		string(envHTTP),
		"devbox",
		"unreachable",
		"ssh://devbox-ssh",
		"read-only",
		string(envSSH),
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected status dialog to contain %q, got:\n%s", want, rendered)
		}
	}

	// Error state uses formatted error and renders unavailable.
	fbErr := newFakeBackend()
	fbErr.peerLinksErr = errors.New("daemon unavailable")
	mErr := NewModel(fbErr)
	errMsg := mErr.loadPeerLinksCmd()()
	updatedErr, _ := mErr.Update(errMsg)
	mErr = updatedErr.(Model)
	errRendered := strings.Join(statusBody(mErr, 120), "\n")
	if !strings.Contains(errRendered, "Peer environments") || !strings.Contains(errRendered, "unavailable") {
		t.Fatalf("expected unavailable peer environments section on error, got:\n%s", errRendered)
	}
}
