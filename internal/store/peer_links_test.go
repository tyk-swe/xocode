package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
)

func TestPeerLinkStoreCRUDAndResolve(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC().Truncate(time.Second)
	envID := domain.NewEnvironmentID()
	link := domain.PeerLink{
		EnvironmentID:  envID,
		Name:           "buildbox",
		Label:          "Build Box",
		CandidateURLs:  []string{"https://10.0.0.1:7420", "https://10.0.0.2:7420"},
		ActiveURL:      "https://10.0.0.2:7420",
		GrantedScope:   config.PairingScopeOperate,
		TokenSecretRef: domain.NewSecretRef(),
		RemoteTokenID:  "pair_abc12345",
		TLSFingerprint: "deadbeef",
		Status:         domain.PeerLinkStatusConnected,
		LastProbedAt:   &now,
		LinkedAt:       now,
		UpdatedAt:      now,
	}
	if err := st.PeerLinks().Upsert(ctx, link); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	byName, ok, err := st.PeerLinks().Resolve(ctx, "buildbox")
	if err != nil || !ok {
		t.Fatalf("Resolve(name): ok=%v err=%v", ok, err)
	}
	if byName.EnvironmentID != envID || byName.ActiveURL != "https://10.0.0.2:7420" || byName.TokenSecretRef != link.TokenSecretRef {
		t.Fatalf("unexpected resolved link: %+v", byName)
	}

	byID, ok, err := st.PeerLinks().Resolve(ctx, string(envID))
	if err != nil || !ok || byID.Name != "buildbox" {
		t.Fatalf("Resolve(envID): ok=%v link=%+v err=%v", ok, byID, err)
	}

	later := now.Add(time.Minute)
	if err := st.PeerLinks().UpdateProbeState(
		ctx, "buildbox", "", "", "", "", "", domain.PeerLinkStatusUnreachable, later, "connection refused",
	); err != nil {
		t.Fatalf("UpdateProbeState: %v", err)
	}

	listed, err := st.PeerLinks().List(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("List: len=%d err=%v", len(listed), err)
	}
	if listed[0].Status != domain.PeerLinkStatusUnreachable || listed[0].LastError != "connection refused" {
		t.Fatalf("unexpected updated link: %+v", listed[0])
	}

	deleted, ok, err := st.PeerLinks().Delete(ctx, string(envID))
	if err != nil || !ok || deleted.Name != "buildbox" {
		t.Fatalf("Delete: ok=%v deleted=%+v err=%v", ok, deleted, err)
	}
	listed, err = st.PeerLinks().List(ctx)
	if err != nil || len(listed) != 0 {
		t.Fatalf("List after delete: len=%d err=%v", len(listed), err)
	}
}

func TestPeerLinkStoreSSHTransport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// SSH transport without ssh_target must be rejected.
	if err := st.PeerLinks().Upsert(ctx, domain.PeerLink{
		Name:         "bad-ssh",
		Transport:    domain.PeerLinkTransportSSH,
		GrantedScope: config.PairingScopeOperate,
	}); err == nil {
		t.Fatalf("expected error for SSH peer link without ssh_target")
	}

	now := time.Now().UTC().Truncate(time.Second)
	envID := domain.NewEnvironmentID()
	link := domain.PeerLink{
		EnvironmentID: envID,
		Name:          "devbox",
		Label:         "Dev Box",
		Transport:     domain.PeerLinkTransportSSH,
		SSHTarget:     "devbox-alias",
		RemoteHome:    "~/.xocode-remote",
		BinaryURL:     "https://releases.example.com/v0.1.0",
		ActiveURL:     "ssh://devbox-alias",
		GrantedScope:  config.PairingScopeOperate,
		Status:        domain.PeerLinkStatusConnected,
		LastProbedAt:  &now,
		LinkedAt:      now,
		UpdatedAt:     now,
	}
	if err := st.PeerLinks().Upsert(ctx, link); err != nil {
		t.Fatalf("Upsert SSH link: %v", err)
	}

	got, ok, err := st.PeerLinks().Resolve(ctx, string(envID))
	if err != nil || !ok {
		t.Fatalf("Resolve(envID): ok=%v err=%v", ok, err)
	}
	if got.Transport != domain.PeerLinkTransportSSH || !got.IsSSH() {
		t.Fatalf("expected ssh transport, got %+v", got)
	}
	if got.SSHTarget != "devbox-alias" || got.RemoteHome != "~/.xocode-remote" || got.BinaryURL != "https://releases.example.com/v0.1.0" {
		t.Fatalf("unexpected SSH metadata: %+v", got)
	}
	if got.TokenSecretRef != "" || len(got.CandidateURLs) != 0 {
		t.Fatalf("expected empty token_secret_ref and candidate_urls for SSH link, got %+v", got)
	}

	deleted, ok, err := st.PeerLinks().Delete(ctx, string(envID))
	if err != nil || !ok || deleted.Name != "devbox" {
		t.Fatalf("Delete(envID): ok=%v deleted=%+v err=%v", ok, deleted, err)
	}
}
