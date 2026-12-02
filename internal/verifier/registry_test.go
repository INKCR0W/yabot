package verifier_test

import (
	"context"
	"slices"
	"testing"

	"github.com/INKCR0W/yabot/internal/verifier"
)

type stubVerifier struct{ kind string }

func (v *stubVerifier) Kind() string { return v.kind }

func (*stubVerifier) Begin(context.Context, verifier.BeginInput) (verifier.Challenge, error) {
	return verifier.Challenge{}, nil
}

func (*stubVerifier) Check(context.Context, verifier.CheckInput) (verifier.Outcome, error) {
	return verifier.Retry, nil
}

func (*stubVerifier) Privacy(string) verifier.Privacy { return verifier.Privacy{} }

func TestRegistryRejectsInvalidRegistrations(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    verifier.Verifier
	}{
		{name: "nil"},
		{name: "empty kind", v: &stubVerifier{}},
		{name: "duplicate", v: &stubVerifier{kind: "widget"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var registry verifier.Registry
			original := &stubVerifier{kind: "widget"}
			if err := registry.Register(original); err != nil {
				t.Fatal(err)
			}
			if err := registry.Register(tc.v); err == nil {
				t.Fatal("invalid registration succeeded")
			}
			if got, ok := registry.Get(original.Kind()); !ok || got != original {
				t.Fatal("invalid registration changed the existing verifier")
			}
			if got := registry.Kinds(); !slices.Equal(got, []string{"widget"}) {
				t.Fatalf("Kinds() = %v, want [widget]", got)
			}
		})
	}
}

func TestRegistryKindsAreSorted(t *testing.T) {
	var registry verifier.Registry
	if len(registry.Kinds()) != 0 {
		t.Fatal("new registry has registered kinds")
	}
	if got, ok := registry.Get("missing"); ok || got != nil {
		t.Fatalf("Get on new registry = (%v, %t), want (nil, false)", got, ok)
	}
	for _, kind := range []string{"zeta", "alpha", "beta"} {
		if err := registry.Register(&stubVerifier{kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"alpha", "beta", "zeta"}
	got := registry.Kinds()
	if !slices.Equal(got, want) {
		t.Fatalf("Kinds() = %v, want %v", got, want)
	}
	got[0] = "modified"
	if got := registry.Kinds(); !slices.Equal(got, want) {
		t.Fatalf("Kinds() after modifying its result = %v, want %v", got, want)
	}
}
