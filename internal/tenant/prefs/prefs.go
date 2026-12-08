package prefs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/INKCR0W/yabot/internal/tenant/contract"
	"github.com/INKCR0W/yabot/internal/tenant/erasure"
)

const componentName = "prefs"

const (
	ErrInvalidLanguage preferenceError = "prefs: invalid language"
	ErrErasing         preferenceError = "prefs: user erasure overlaps the write"
)

type preferenceError string

func (e preferenceError) Error() string { return string(e) }

type Deps struct {
	Store interface {
		// Write calls done once per accepted operation, in queue order after the transaction ends.
		Write(op store.Op, done func(error)) error
		Read() *sql.DB
	}
	Erasure *erasure.Gate
}

type Prefs struct {
	deps      Deps
	languages atomic.Pointer[map[int64]string]
}

var _ contract.UserEraser = (*Prefs)(nil)

func New(deps Deps) (*Prefs, error) {
	if deps.Store == nil || deps.Erasure == nil {
		return nil, errors.New("prefs: store and erasure gate are required")
	}
	p := &Prefs{deps: deps}
	languages := make(map[int64]string)
	p.languages.Store(&languages)
	return p, nil
}

func Migrations() []store.Migration {
	const schema = `CREATE TABLE user_prefs (
		user_id INTEGER PRIMARY KEY,
		language TEXT NOT NULL
	);`
	return []store.Migration{{Component: componentName, Version: 1, SQL: schema}}
}

func (p *Prefs) Name() string { return componentName }

// Start preloads preferences before callers can write.
func (p *Prefs) Start(ctx context.Context) error {
	languages, err := loadLanguages(ctx, p.deps.Store.Read())
	if err != nil {
		return fmt.Errorf("load language preferences: %w", err)
	}
	p.languages.Store(&languages)
	return nil
}

func (p *Prefs) Stop(context.Context) error { return nil }

// Language returns an empty string if the user follows Telegram's language.
func (p *Prefs) Language(userID int64) string {
	return (*p.languages.Load())[userID]
}

// SetLanguage accepts "zh", "en", or "" to clear the preference.
func (p *Prefs) SetLanguage(ctx context.Context, userID int64, lang string) error {
	switch lang {
	case "", "zh", "en":
	default:
		return ErrInvalidLanguage
	}
	mark := p.deps.Erasure.Mark()
	return p.write(ctx, userID, lang, func(tx *sql.Tx) error {
		if !p.deps.Erasure.Clean(userID, mark) {
			return ErrErasing
		}
		if lang == "" {
			return deleteLanguage(tx, userID)
		}
		_, err := tx.Exec(`INSERT INTO user_prefs (user_id, language) VALUES (?, ?)
			ON CONFLICT (user_id) DO UPDATE SET language = excluded.language`, userID, lang)
		return err
	})
}

func (p *Prefs) DeleteUser(ctx context.Context, userID int64) error {
	return p.write(ctx, userID, "", func(tx *sql.Tx) error {
		return deleteLanguage(tx, userID)
	})
}

func (p *Prefs) write(ctx context.Context, userID int64, lang string, op store.Op) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	if err := p.deps.Store.Write(op, func(err error) {
		if err == nil {
			p.publish(userID, lang)
		}
		done <- err
	}); err != nil {
		return err
	}
	// A queued erase must settle before its caller can release the gate.
	return <-done
}

// The store publishes writes in queue order on its writer goroutine.
func (p *Prefs) publish(userID int64, lang string) {
	current := *p.languages.Load()
	if current[userID] == lang {
		return
	}
	next := maps.Clone(current)
	if lang == "" {
		delete(next, userID)
	} else {
		next[userID] = lang
	}
	p.languages.Store(&next)
}

func loadLanguages(ctx context.Context, db *sql.DB) (_ map[int64]string, err error) {
	rows, err := db.QueryContext(ctx, `SELECT user_id, language FROM user_prefs`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()

	languages := make(map[int64]string)
	for rows.Next() {
		var userID int64
		var lang string
		if err := rows.Scan(&userID, &lang); err != nil {
			return nil, err
		}
		languages[userID] = lang
	}
	return languages, rows.Err()
}

func deleteLanguage(tx *sql.Tx, userID int64) error {
	_, err := tx.Exec(`DELETE FROM user_prefs WHERE user_id = ?`, userID)
	return err
}
