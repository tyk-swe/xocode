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
