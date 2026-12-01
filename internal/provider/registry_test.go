package provider_test

import (
	"context"
	"testing"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/mock"
)

func TestRegistryRegisterListAndProbeAll(t *testing.T) {
	t.Parallel()
	reg := provider.NewRegistry()
	a1 := mock.New(mock.WithInstanceID("zeta"), mock.WithDisplayName("Zeta"))
	a2 := mock.New(mock.WithInstanceID("alpha"), mock.WithDisplayName("Alpha"))

	if err := reg.Register(a1); err != nil {
		t.Fatalf("Register a1: %v", err)
	}
	if err := reg.Register(a2); err != nil {
		t.Fatalf("Register a2: %v", err)
	}

	listed := reg.List()
	if len(listed) != 2 || listed[0].InstanceID() != "alpha" || listed[1].InstanceID() != "zeta" {
		t.Fatalf("expected sorted list [alpha zeta], got %+v", listed)
	}

	probes := reg.ProbeAll(context.Background())
	if len(probes) != 2 || !probes[0].Available || probes[0].InstanceID != "alpha" {
		t.Fatalf("unexpected ProbeAll results: %+v", probes)
	}

	if _, err := reg.MustGet(domain.ProviderInstanceID("missing")); err == nil {
		t.Fatal("expected error for missing provider")
	}

	reg.Unregister("alpha")
	if _, ok := reg.Get("alpha"); ok {
		t.Fatal("expected alpha to be unregistered")
	}
}
