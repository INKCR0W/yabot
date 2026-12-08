package main

import (
	"context"

	"github.com/INKCR0W/yabot/internal/feature/guard"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/console"
	"github.com/INKCR0W/yabot/internal/verifier"
)

// authzCloser gives authz a place in the stop order: it starts before the sender so its
// log queue closes only after the sender has stopped.
type authzCloser struct{ authz *authz.Authz }

func (authzCloser) Name() string                     { return "authz" }
func (authzCloser) Start(context.Context) error      { return nil }
func (c authzCloser) Stop(ctx context.Context) error { return c.authz.Close(ctx) }

// guardPurger breaks the construction cycle between chats, which needs guard as a purger,
// and guard, which needs chats. The guard is bound before anything starts.
type guardPurger struct{ guard *guard.Guard }

func (p *guardPurger) PurgeChat(ctx context.Context, chatID int64, valid func() bool) error {
	return p.guard.PurgeChat(ctx, chatID, valid)
}

// verifierPrivacy reports the privacy notes of every registered verifier in kind order.
func verifierPrivacy(registry *verifier.Registry) func(lang string) []console.VerifierPrivacy {
	var verifiers []verifier.Verifier
	for _, kind := range registry.Kinds() {
		v, _ := registry.Get(kind)
		verifiers = append(verifiers, v)
	}
	return func(lang string) []console.VerifierPrivacy {
		notes := make([]console.VerifierPrivacy, 0, len(verifiers))
		for _, v := range verifiers {
			p := v.Privacy(lang)
			notes = append(notes, console.VerifierPrivacy{Kind: v.Kind(), Name: p.Name, Data: p.Data, PolicyURL: p.PolicyURL})
		}
		return notes
	}
}
