package moderation

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/INKCR0W/yabot/internal/platform/sender"
	"github.com/INKCR0W/yabot/internal/platform/telegram"
	"github.com/INKCR0W/yabot/internal/tenant/authz"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
)

const (
	testChat = int64(-100)
	testUser = int64(7)
)

type fixture struct {
	member   authz.Member
	addErr   error
	enqueue  func(sender.Request) error
	steps    []string
	migrated int64
}

func (f *fixture) Member(context.Context, int64, int64) (authz.Member, error) { return f.member, nil }

func (f *fixture) Add(_ context.Context, _ peerlist.Kind, _, _ int64, _ func() bool) error {
	f.steps = append(f.steps, "add")
	return f.addErr
}

func (f *fixture) ReportMigrated(_, newID int64) { f.migrated = newID }

func (f *fixture) Enqueue(r sender.Request) error {
	f.steps = append(f.steps, r.Method)
	return f.enqueue(r)
}

func newModeration(t *testing.T, f *fixture) *Moderation {
	t.Helper()
	m, err := New(Deps{Authz: f, Lists: f, Chats: f, Sender: f, DeclinePending: func(int64, int64) { f.steps = append(f.steps, "decline") }})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBanRemovalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result sender.Result
		want   Outcome
	}{
		{"removed", sender.Result{Outcome: telegram.Outcome{Class: telegram.OK}}, Removed},
		{"no permission", sender.Result{Outcome: telegram.Outcome{Class: telegram.Permission}}, NoPermission},
		{"left meanwhile", sender.Result{Outcome: telegram.Outcome{Class: telegram.Done, Reason: telegram.UserMissing}}, Absent},
		{"no answer", sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}, Ambiguous: true}, Unconfirmed},
		{"never sent", sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}, Dropped: sender.Expired}, NotRemoved},
		{"shut down while sending", sender.Result{Outcome: telegram.Outcome{Class: telegram.Retry}, Dropped: sender.Shutdown, Ambiguous: true}, Unconfirmed},
		{"migrated", sender.Result{Outcome: telegram.Outcome{Class: telegram.Migrated, MigrateTo: -200}}, NotRemoved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{member: authz.Member{Present: true}, enqueue: func(r sender.Request) error {
				r.Done(tc.result)
				return nil
			}}
			got, err := newModeration(t, f).Ban(t.Context(), testChat, models.ChatTypeSupergroup, testUser, nil)
			if err != nil || got != tc.want {
				t.Errorf("Ban = %q, %v, want %q", got, err, tc.want)
			}
			if want := []string{"add", "decline", "unbanChatMember"}; !slices.Equal(f.steps, want) {
				t.Errorf("steps = %v, want %v", f.steps, want)
			}
			if f.migrated != tc.result.Outcome.MigrateTo {
				t.Errorf("reported migration to %d, want %d", f.migrated, tc.result.Outcome.MigrateTo)
			}
		})
	}
}

func TestBanCanceledDuringRemovalIsUnconfirmed(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	f := &fixture{member: authz.Member{Present: true}, enqueue: func(sender.Request) error {
		cancel()
		return nil
	}}
	if got, err := newModeration(t, f).Ban(ctx, testChat, models.ChatTypeSupergroup, testUser, nil); err != nil || got != Unconfirmed {
		t.Errorf("Ban = %q, %v, want %q because the request may still run", got, err, Unconfirmed)
	}
}

func TestFailedBlacklistWriteDeclinesNothing(t *testing.T) {
	f := &fixture{member: authz.Member{Present: true}, addErr: peerlist.ErrFull}
	if _, err := newModeration(t, f).Ban(t.Context(), testChat, models.ChatTypeSupergroup, testUser, nil); !errors.Is(err, peerlist.ErrFull) {
		t.Errorf("Ban = %v, want ErrFull", err)
	}
	if !slices.Equal(f.steps, []string{"add"}) {
		t.Errorf("steps = %v, want only the failed write", f.steps)
	}
}
