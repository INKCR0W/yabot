package settings

import (
	"context"
	"database/sql"
	"testing"
	"testing/synctest"

	"github.com/INKCR0W/yabot/internal/platform/store"
)

func TestPatchActorAcrossUserErasure(t *testing.T) {
	const (
		beforeErasure = iota
		duringErasure
		afterErasure
		noMark
	)
	const userID = 42
	for _, tc := range []struct {
		name                string
		markWhen            int
		commitDuringErasure bool
		wantActor           sql.NullInt64
	}{
		{name: "marked before erasure, committed after"},
		{name: "marked and committed during erasure", markWhen: duringErasure, commitDuringErasure: true},
		{name: "marked during erasure, committed after", markWhen: duringErasure},
		{name: "marked after erasure", markWhen: afterErasure, wantActor: sql.NullInt64{Int64: userID, Valid: true}},
		{name: "zero mark", markWhen: noMark},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, h, s := newSampleRegistry(t, nil)
			actor := Actor{UserID: userID, Public: true}
			if tc.markWhen == beforeErasure {
				actor.Erasure = r.erasure.Mark()
			}
			end := r.erasure.Begin(userID)
			defer end()
			if tc.markWhen == duringErasure {
				actor.Erasure = r.erasure.Mark()
			}
			if !tc.commitDuringErasure {
				end()
			}
			if tc.markWhen == afterErasure {
				actor.Erasure = r.erasure.Mark()
			}

			const chatID = 1
			result, err := h.Patch(t.Context(), chatID, actor, parsePatch(t, `{"enabled":true}`), defaultETag, alwaysValid)
			if err != nil {
				t.Fatal(err)
			}
			if !storedSample(t, s, chatID).Enabled || result.ETag == defaultETag {
				t.Fatalf("Patch did not save changed settings: %+v", result)
			}
			requireStoredActor(t, s, chatID, tc.wantActor)
		})
	}
}

func TestPatchAnonymizesIdentityInWriteQueueDuringErasure(t *testing.T) {
	for _, tc := range []struct {
		name               string
		beginBeforeEnqueue bool
	}{
		{name: "erasure starts after enqueue"},
		{name: "erasure starts before enqueue", beginBeforeEnqueue: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				watch, queued, _ := watchQueuedWrite(1)
				r, h, s := newSampleRegistry(t, watch)
				resume := holdStoreWriter(t, s)
				const userID = 42

				var end func()
				if tc.beginBeforeEnqueue {
					end = r.erasure.Begin(userID)
					defer end()
				}
				patched := startPublicPatch(t, h, 1, userID, `{"enabled":true}`, defaultETag)
				requireWriteQueued(t, queued, patched)
				if !tc.beginBeforeEnqueue {
					end = r.erasure.Begin(userID)
					defer end()
				}

				resume()
				requireFinished(t, "Patch", patched)
				requireAnonymousUpdate(t, r, h, s, defaultETag)
				if err := r.DeleteUser(t.Context(), userID); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestConcurrentPatchesCanCommitWhileDeleteUserWaitsBetweenWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows int
	}{
		{name: "after terminal batch"},
		{name: "between batches", rows: 501},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pause, batchCommitted, resume := pauseWrite()
				defer resume()
				r, h, s := newSampleRegistry(t, interceptWrite(1, func(st Store, op store.Op, done func(error)) error {
					completed := make(chan struct{})
					if err := st.Write(op, func(err error) {
						done(err)
						close(completed)
					}); err != nil {
						return err
					}
					<-completed
					pause()
					return nil
				}))
				if tc.rows > 0 {
					seedPrivacyAudit(t, s, 9, 42, 0, tc.rows)
				}
				erased := startDeleteUser(t, r, 42)
				<-batchCommitted

				other := startPublicPatch(t, h, 2, 43, `{"enabled":true}`, defaultETag)
				requireFinished(t, "other user's Patch", other)
				requireActorRows(t, s, 43, 1)

				same := startPublicPatch(t, h, 1, 42, `{"enabled":true}`, defaultETag)
				requireFinished(t, "erased user's Patch", same)
				requireAnonymousUpdate(t, r, h, s, defaultETag)
				resume()
				requireFinished(t, "DeleteUser", erased)
				requireActorRows(t, s, 42, 0)

				fresh := startPublicPatch(t, h, 1, 42, `{"mode":"fast"}`, storedETag(t, s, 1))
				requireFinished(t, "Patch started after DeleteUser", fresh)
				requireActorRows(t, s, 42, 1)
				requireActorRows(t, s, 43, 1)
			})
		})
	}
}

func TestDeleteUserClearsIdentityWrittenByAnOpAlreadyExecuting(t *testing.T) {
	pause, sqlFinished, resume := pauseWrite()
	defer resume()
	deleteQueued := make(chan struct{})
	r, h, s := newSampleRegistry(t, interceptWrites(map[uint64]writeHook{
		1: func(st Store, op store.Op, done func(error)) error {
			return st.Write(afterOp(op, pause), done)
		},
		2: func(st Store, op store.Op, done func(error)) error {
			err := st.Write(op, done)
			if err == nil {
				close(deleteQueued)
			}
			return err
		},
	}))
	t.Cleanup(resume)
	patched := startPublicPatch(t, h, 1, 42, `{"enabled":true}`, defaultETag)
	<-sqlFinished
	erased := startDeleteUser(t, r, 42)
	requireWriteQueued(t, deleteQueued, erased)
	resume()
	if err := <-patched; err != nil {
		t.Fatal(err)
	}
	if err := <-erased; err != nil {
		t.Fatal(err)
	}
	requireActorRows(t, s, 42, 0)
	requireAnonymousUpdate(t, r, h, s, defaultETag)
}

func startDeleteUser(t *testing.T, r *Registry, userID int64) <-chan error {
	done := make(chan error, 1)
	go func() { done <- eraseSettingsUser(t.Context(), r, userID) }()
	return done
}

func eraseSettingsUser(ctx context.Context, r *Registry, userID int64) error {
	end := r.erasure.Begin(userID)
	defer end()
	return r.DeleteUser(ctx, userID)
}

func startPublicPatch(t *testing.T, h *Handle[sampleSettings], chatID, userID int64, raw, etag string) <-chan error {
	t.Helper()
	patch := parsePatch(t, raw)
	actor := Actor{UserID: userID, Public: true, Erasure: h.registry.erasure.Mark()}
	done := make(chan error, 1)
	go func(ctx context.Context) {
		_, err := h.Patch(ctx, chatID, actor, patch, etag, alwaysValid)
		done <- err
	}(t.Context())
	return done
}

func requireFinished(t *testing.T, operation string, done <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s returned %v", operation, err)
		}
	default:
		t.Fatalf("%s is still waiting", operation)
	}
}

func requireAnonymousUpdate(t *testing.T, r *Registry, h *Handle[sampleSettings], s *store.Store, previousETag string) {
	t.Helper()
	const chatID = 1
	requireStoredActor(t, s, chatID, sql.NullInt64{})
	etag, stored := storedETag(t, s, chatID), storedSample(t, s, chatID)
	if !stored.Enabled || etag == previousETag {
		t.Errorf("anonymous write left stale settings: %+v, etag %q", stored, etag)
	}
	requireSampleSnapshot(t, r, h, chatID, stored, etag)
}

func requireStoredActor(t *testing.T, s *store.Store, chatID int64, want sql.NullInt64) {
	t.Helper()
	var updatedBy, auditActor sql.NullInt64
	db := s.Read()
	if err := db.QueryRowContext(t.Context(), `SELECT updated_by FROM chat_settings WHERE chat_id = ?`, chatID).Scan(&updatedBy); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT actor FROM settings_audit WHERE chat_id = ? ORDER BY id DESC LIMIT 1`, chatID).Scan(&auditActor); err != nil {
		t.Fatal(err)
	}
	if updatedBy != want || auditActor != want {
		t.Errorf("updated_by = %v, audit actor = %v, want %v for both", updatedBy, auditActor, want)
	}
}
