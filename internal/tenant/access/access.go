// Package access decides who besides the owner may manage a group: administrators with permission to ban, if the
// owner opened the group to them, and the people on the group's access allowlist.
package access

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"

	"github.com/INKCR0W/yabot/internal/platform/i18n"
	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
	"github.com/INKCR0W/yabot/internal/tenant/peerlist"
	"github.com/INKCR0W/yabot/internal/tenant/settings"
)

//go:embed en.toml zh-Hans.toml
var translations embed.FS

const (
	// Feature names the settings; saving them should be followed by a Probe, which reports the administrators.
	Feature   = "access"
	whoAdmins = "admins"
	whoOwner  = "owner"
)

// Basis is why a user may manage a group. It comes from stored data, so the caller still confirms it with Telegram.
type Basis uint8

const (
	None   Basis = iota
	Listed       // On the access allowlist: must be in the group.
	Admin        // Must be an administrator with permission to ban.
)

type accessSettings struct {
	Who string `json:"who"`
}

type Deps struct {
	Lists *peerlist.Lists
	// Erasure must be shared with the module that erases users from Lists.
	Erasure *erasure.Gate
	Log     *slog.Logger
}

// Access is ready after RegisterSettings.
type Access struct {
	deps     Deps
	settings *settings.Handle[accessSettings]
	catalog  Catalog
}

type Catalog interface {
	Register(namespace string, fsys fs.FS) error
	T(lang, key string, args i18n.Args) string
}

var _ contract.Summarizer = (*Access)(nil)

func New(d Deps) (*Access, error) {
	if d.Lists == nil || d.Erasure == nil || d.Log == nil {
		return nil, errors.New("access: lists, erasure gate and logger are required")
	}
	return &Access{deps: d}, nil
}

// RegisterSettings adds the settings page. The settings app shows features in the order they are registered.
func (a *Access) RegisterSettings(r *settings.Registry, catalog Catalog) error {
	if err := catalog.Register(Feature, translations); err != nil {
		return fmt.Errorf("register access translations: %w", err)
	}
	const prefix = Feature + ".settings."
	a.catalog = catalog
	a.settings = settings.Register[accessSettings](r, settings.Spec{
		Feature: Feature, Version: 1, PermGroup: Feature, Title: prefix + "title", NotCopied: true,
		Groups: []settings.GroupMeta{{ID: Feature, Title: prefix + "title"}},
		Fields: []settings.Field{{
			Key: "who", Type: settings.FieldEnum, Group: Feature,
			Label: prefix + "who", Help: prefix + "who_help",
			Default: json.RawMessage(`"owner"`),
			Options: []settings.Option{
				{Value: whoOwner, Label: prefix + whoOwner},
				{Value: whoAdmins, Label: prefix + whoAdmins},
			},
		}},
	})
	return nil
}

func (a *Access) Basis(chatID, userID int64) Basis {
	switch {
	case a.deps.Lists.Listed(peerlist.Managers, chatID, userID):
		return Listed
	case a.openToAdmins(chatID) && a.deps.Lists.Listed(peerlist.Admins, chatID, userID):
		return Admin
	default:
		return None
	}
}

// ChatsOf returns the groups where Basis is not None, in ascending order.
func (a *Access) ChatsOf(userID int64) []int64 {
	ids := a.deps.Lists.ChatsListing(peerlist.Managers, userID)
	for _, chatID := range a.deps.Lists.ChatsListing(peerlist.Admins, userID) {
		if a.openToAdmins(chatID) {
			ids = append(ids, chatID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// ObserveAdmins takes the administrators with permission to ban that Telegram just reported. They are stored only
// while the group is open to them. It does not block; mark was taken before the report was requested, and
// valid runs in the write transaction.
func (a *Access) ObserveAdmins(chatID int64, admins []int64, mark erasure.Mark, valid func() bool) {
	keep := func(userID int64) bool { return a.openToAdmins(chatID) && a.deps.Erasure.Clean(userID, mark) }
	a.deps.Lists.ReplaceAdmins(chatID, admins, keep, valid, func(err error) {
		level := slog.LevelError
		if errors.Is(err, store.ErrBusy) {
			level = slog.LevelWarn
		}
		a.deps.Log.Log(context.Background(), level, "store group administrators", "chat_id", chatID, "error", err)
	})
}

func (a *Access) openToAdmins(chatID int64) bool {
	return a.settings.Get(chatID).Who == whoAdmins
}

func (a *Access) Summary(_ context.Context, chatID int64, lang string) (contract.Summary, bool) {
	return contract.Summary{
		Feature: Feature,
		Title:   a.catalog.T(lang, Feature+".settings.title", nil),
		Lines:   []string{a.catalog.T(lang, Feature+".settings."+a.settings.Get(chatID).Who, nil)},
	}, true
}
