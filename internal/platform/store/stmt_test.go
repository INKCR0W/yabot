package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"slices"
	"sync"
	"testing"
)

func insertItem(s *Store) *Statement {
	return s.Statement("INSERT INTO items(id) VALUES (?)")
}

func execItem(insert *Statement, id int) Op {
	return func(tx *sql.Tx) error {
		_, err := insert.Exec(tx, id)
		return err
	}
}

// cachedStatement runs on the writer goroutine and reports the statement prepared for st.
func cachedStatement(t *testing.T, s *Store, st *Statement) *sql.Stmt {
	t.Helper()
	var stmt *sql.Stmt
	if err := s.WriteWait(t.Context(), func(*sql.Tx) error {
		stmt = st.stmt
		return nil
	}); err != nil {
		t.Fatalf("inspect statement cache: %v", err)
	}
	return stmt
}

func TestStatementPreparesAfterFirstBatch(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	startBatchTestStore(t, s)
	if err := s.WriteWait(t.Context(), func(tx *sql.Tx) error {
		if insert.stmt != nil {
			t.Error("statement was prepared before its first batch")
		}
		return execItem(insert, 1)(tx)
	}); err != nil {
		t.Fatal(err)
	}
	first := cachedStatement(t, s, insert)
	if first == nil {
		t.Fatal("statement was not prepared after its first batch")
	}
	if cachedStatement(t, s, s.savepoint) == nil || cachedStatement(t, s, s.release) == nil {
		t.Error("savepoint statements were not prepared")
	}
	if cachedStatement(t, s, s.rollbackTo) != nil {
		t.Error("unused savepoint rollback was prepared")
	}
	for id := 2; id <= 4; id++ {
		if err := s.WriteWait(t.Context(), execItem(insert, id)); err != nil {
			t.Fatal(err)
		}
	}
	if got := cachedStatement(t, s, insert); got != first {
		t.Error("cached statement was replaced")
	}
	if len(s.prepared) != 3 {
		t.Errorf("prepared statements = %d, want 3", len(s.prepared))
	}

	// A substituted statement shows that Exec runs the prepared statement rather than the query text.
	marker, err := s.write.Prepare("INSERT INTO items(id) VALUES (? + 100)")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WriteWait(t.Context(), func(tx *sql.Tx) error {
		insert.stmt = marker
		return first.Close()
	}); err != nil {
		t.Fatal(err)
	}
	if s.batchTx.Load() != nil {
		t.Error("finished transaction is still the batch transaction")
	}
	if err := s.WriteWait(t.Context(), execItem(insert, 5)); err != nil {
		t.Fatal(err)
	}
	assertBatchIDs(t, s, 1, 2, 3, 4, 105)
}

func TestStatementSharesOneHandlePerQuery(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	const n = 8
	handles := make(chan *Statement, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() { handles <- insertItem(s) })
	}
	wg.Wait()
	close(handles)
	first := <-handles
	for st := range handles {
		if st != first {
			t.Fatal("the same query returned different handles")
		}
	}
	if other := s.Statement("INSERT INTO items(id) VALUES (? + 1)"); other == first {
		t.Fatal("different queries shared a handle")
	}
	startBatchTestStore(t, s)
	for id := 1; id <= 3; id++ {
		if err := s.WriteWait(t.Context(), execItem(insertItem(s), id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WriteWait(t.Context(), func(*sql.Tx) error {
		count := 0
		for _, st := range s.prepared {
			if st.query == first.query {
				count++
			}
		}
		if count != 1 {
			t.Errorf("query prepared %d times, want once", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertBatchIDs(t, s, 1, 2, 3)
}

func TestStatementRollsBackFailedOperations(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	startBatchTestStore(t, s)
	if err := s.WriteWait(t.Context(), execItem(insert, 1)); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("rejected")
	for round := range 2 {
		base := 10 * (round + 1)
		results := queueBatchTestOps(t, s,
			execItem(insert, base),
			func(tx *sql.Tx) error {
				if err := execItem(insert, base+1)(tx); err != nil {
					return err
				}
				return rejected
			},
			execItem(insert, 1), // Constraint failure on a prepared statement.
			execItem(insert, base+2),
		)
		requireBatchSuccess(t, results, 0)
		if err := nextBatchResult(t, results, 1); !errors.Is(err, rejected) {
			t.Errorf("rejected operation completion = %v", err)
		}
		var opErr *OpError
		if err := nextBatchResult(t, results, 2); !errors.As(err, &opErr) {
			t.Errorf("duplicate insert completion = %v, want OpError", err)
		}
		requireBatchSuccess(t, results, 3)
	}
	if cachedStatement(t, s, s.rollbackTo) == nil {
		t.Error("savepoint rollback was not prepared")
	}
	assertBatchIDs(t, s, 1, 10, 12, 20, 22)
}

func TestStatementPreparesAgainAfterWriterConnectionIsReplaced(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	startBatchTestStore(t, s)
	if err := s.WriteWait(t.Context(), execItem(insert, 1)); err != nil {
		t.Fatal(err)
	}
	cached := cachedStatement(t, s, insert)
	if cached == nil {
		t.Fatal("query was not prepared")
	}

	conn, err := s.write.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The pool discards a connection whose raw use reports ErrBadConn, finalizing its statements.
	if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("discard writer connection: %v", err)
	}
	if err := conn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		t.Fatal(err)
	}
	if open := s.write.Stats().OpenConnections; open != 0 {
		t.Fatalf("open writer connections = %d, want 0", open)
	}

	for id := 2; id <= 3; id++ {
		if err := s.WriteWait(t.Context(), execItem(insert, id)); err != nil {
			t.Fatalf("write after reconnect: %v", err)
		}
	}
	if got := cachedStatement(t, s, insert); got != cached {
		t.Error("cached statement was replaced after reconnect")
	}
	assertBatchIDs(t, s, 1, 2, 3)
}

// A statement whose preparation fails is prepared again after the next batch that runs it.
func TestStatementPreparesAgainAfterFailedPreparation(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := s.Statement("INSERT INTO scratch(id) VALUES (?)")
	startBatchTestStore(t, s)
	exec := func(dropAfter bool) Op {
		return func(tx *sql.Tx) error {
			if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS scratch (id INTEGER)"); err != nil {
				return err
			}
			if _, err := insert.Exec(tx, 1); err != nil {
				return err
			}
			if dropAfter {
				// Preparing after the batch fails because the table is gone.
				_, err := tx.Exec("DROP TABLE scratch")
				return err
			}
			return nil
		}
	}
	if err := s.WriteWait(t.Context(), exec(true)); err != nil {
		t.Fatal(err)
	}
	if cachedStatement(t, s, insert) != nil {
		t.Fatal("statement was prepared against a dropped table")
	}
	if err := s.WriteWait(t.Context(), exec(false)); err != nil {
		t.Fatal(err)
	}
	if cachedStatement(t, s, insert) == nil {
		t.Fatal("statement was not prepared after the batch following a failed preparation")
	}
}

func TestStatementOutsideWriterBatchRunsUnprepared(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	tx, err := s.write.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := insert.Exec(tx, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if insert.stmt != nil || insert.pending || len(s.unprepared) != 0 {
		t.Error("statement used outside a writer batch was queued for preparation")
	}
	assertBatchIDs(t, s, 1)
}

func TestStopClosesCachedStatements(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	startBatchTestStore(t, s)
	if err := s.WriteWait(t.Context(), execItem(insert, 1)); err != nil {
		t.Fatal(err)
	}
	stmt := cachedStatement(t, s, insert)
	if stmt == nil {
		t.Fatal("statement was not prepared")
	}
	if err := s.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if insert.stmt != nil || len(s.prepared) != 0 {
		t.Error("prepared statements remain after stop")
	}
	if _, err := stmt.Exec(2); err == nil || err.Error() != "sql: statement is closed" {
		t.Errorf("exec on cached statement after stop = %v, want closed statement", err)
	}
}

// Each store's statements are owned by its writer goroutine. A statement run in another store's batch runs unprepared.
func TestStatementConcurrentStores(t *testing.T) {
	const writers, perWriter = 4, 25
	var stores []*Store
	var inserts []*Statement
	for range 2 {
		s := openBatchTestStore(t, newTestDeps(t))
		inserts = append(inserts, insertItem(s))
		startBatchTestStore(t, s)
		stores = append(stores, s)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(stores)*writers*perWriter)
	for n, s := range stores {
		for w := range writers {
			wg.Go(func() {
				for i := range perWriter {
					id := w*perWriter + i + 1
					errs <- s.WriteWait(context.Background(), execItem(inserts[(n+id)%2], id))
				}
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := make([]int, writers*perWriter)
	for i := range want {
		want[i] = i + 1
	}
	for n, s := range stores {
		assertBatchIDs(t, s, want...)
		if cachedStatement(t, s, inserts[n]) == nil {
			t.Errorf("store %d did not prepare its statement", n)
		}
		if err := s.WriteWait(t.Context(), func(*sql.Tx) error {
			for _, st := range slices.Concat(s.prepared, s.unprepared) {
				if st.store != s {
					t.Errorf("store %d queued another store's statement", n)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStatementReusedWithinAndAcrossBatches(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	startBatchTestStore(t, s)
	if err := s.WriteWait(t.Context(), execItem(insert, 1)); err != nil {
		t.Fatal(err)
	}
	insertAll := func(ids ...int) Op {
		return func(tx *sql.Tx) error {
			for _, id := range ids {
				if err := execItem(insert, id)(tx); err != nil {
					return err
				}
			}
			return nil
		}
	}
	rejected := errors.New("rejected")
	gate, gateResults := blockBatchWriter(t, s)
	results := queueBatchTestOps(t, s,
		insertAll(10, 11),
		insertAll(12),
		func(tx *sql.Tx) error {
			if err := insertAll(13)(tx); err != nil {
				return err
			}
			return rejected
		},
		insertAll(10),
		insertAll(14, 15),
	)
	gate.release()
	requireBatchSuccess(t, gateResults, 0)
	requireBatchSuccess(t, results, 0)
	requireBatchSuccess(t, results, 1)
	if err := nextBatchResult(t, results, 2); !errors.Is(err, rejected) {
		t.Errorf("rejected operation completion = %v", err)
	}
	var opErr *OpError
	if err := nextBatchResult(t, results, 3); !errors.As(err, &opErr) {
		t.Errorf("duplicate insert completion = %v, want OpError", err)
	}
	requireBatchSuccess(t, results, 4)
	for id := 20; id <= 22; id++ {
		if err := s.WriteWait(t.Context(), insertAll(id, id+10)); err != nil {
			t.Fatalf("batch after reuse: %v", err)
		}
	}
	assertBatchIDs(t, s, 1, 10, 11, 12, 14, 15, 20, 21, 22, 30, 31, 32)
}

func TestStatementWorksAfterAbortedBatch(t *testing.T) {
	for _, test := range []struct {
		name  string
		abort Op
		hook  bool
	}{
		{"operation", rollBackBatchTransaction, false},
		{"before commit", func(*sql.Tx) error { return nil }, true},
		{"commit", insertBatchOrphan, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := openBatchTestStore(t, newTestDeps(t))
			createBatchChildTable(t, s)
			if test.hook {
				attempts := 0
				s.hooks = &storeHooks{beforeCommit: func(*sql.Tx) error {
					attempts++
					if attempts == 2 {
						return errors.New("injected commit failure")
					}
					return nil
				}}
			}
			insert := insertItem(s)
			startBatchTestStore(t, s)
			if err := s.WriteWait(t.Context(), execItem(insert, 1)); err != nil {
				t.Fatal(err)
			}
			err := s.WriteWait(t.Context(), func(tx *sql.Tx) error {
				if err := execItem(insert, 2)(tx); err != nil {
					return err
				}
				return test.abort(tx)
			})
			if !errors.Is(err, ErrAborted) {
				t.Fatalf("aborting batch = %v, want ErrAborted", err)
			}
			for id := 3; id <= 4; id++ {
				if err := s.WriteWait(t.Context(), execItem(insert, id)); err != nil {
					t.Fatalf("batch after abort: %v", err)
				}
			}
			assertBatchIDs(t, s, 1, 3, 4)
		})
	}
}

func TestStatementOnAnotherTransactionDuringBatchRunsThere(t *testing.T) {
	s := openBatchTestStore(t, newTestDeps(t))
	other := openBatchTestStore(t, newTestDeps(t))
	insert := insertItem(s)
	startBatchTestStore(t, s)
	if err := s.WriteWait(t.Context(), execItem(insert, 1)); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteWait(t.Context(), func(tx *sql.Tx) error {
		if err := execItem(insert, 2)(tx); err != nil {
			return err
		}
		otherTx, err := other.write.BeginTx(t.Context(), nil)
		if err != nil {
			return err
		}
		if err := execItem(insert, 3)(otherTx); err != nil {
			return errors.Join(err, otherTx.Rollback())
		}
		if err := otherTx.Commit(); err != nil {
			return err
		}
		return execItem(insert, 4)(tx)
	}); err != nil {
		t.Fatal(err)
	}
	assertBatchIDs(t, s, 1, 2, 4)
	assertBatchIDs(t, other, 3)
}
