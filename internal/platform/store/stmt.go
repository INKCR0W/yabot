package store

import "database/sql"

// Statement is a fixed query that writer batches run as a statement prepared on the writer connection.
// It stays prepared until the store stops.
// It must not be copied: the store clears per-batch state only on the handle it returned.
type Statement struct {
	store *Store
	query string
	// Owned by the writer goroutine.
	stmt    *sql.Stmt
	bound   *sql.Stmt // stmt bound to the current batch transaction; nil between batches.
	pending bool
}

// Statement returns the store's single handle for query, so the same text is prepared once.
// Statement itself may be called concurrently. Exec takes no lock: within a batch, handles must be used only
// by the goroutine running the Op, one call at a time.
func (s *Store) Statement(query string) *Statement {
	s.statementsMu.Lock()
	defer s.statementsMu.Unlock()
	if st := s.statements[query]; st != nil {
		return st
	}
	if s.statements == nil {
		s.statements = make(map[string]*Statement)
	}
	st := &Statement{store: s, query: query}
	s.statements[query] = st
	return st
}

// Exec runs the statement on tx. Outside this store's current writer batch it runs the query unprepared.
// In a batch, a statement not yet prepared runs unprepared and is prepared after the batch, when the writer connection is free.
func (st *Statement) Exec(tx *sql.Tx, args ...any) (sql.Result, error) {
	s := st.store
	if tx != s.batchTx.Load() {
		return tx.Exec(st.query, args...)
	}
	if st.stmt == nil {
		if !st.pending {
			st.pending = true
			s.unprepared = append(s.unprepared, st)
		}
		return tx.Exec(st.query, args...)
	}
	// database/sql reuses the statement already prepared on this connection and prepares it again only after a reconnect.
	// The binding lasts for the rest of the batch; the transaction closes it when it ends.
	if st.bound == nil {
		st.bound = tx.Stmt(st.stmt)
	}
	return st.bound.Exec(args...)
}

func (s *Store) prepareStatements() {
	for i, st := range s.unprepared {
		s.unprepared[i] = nil
		st.pending = false
		stmt, err := s.write.Prepare(st.query)
		if err != nil {
			// Retried after the next batch that runs it.
			s.log.Warn("store could not prepare statement", "error", err)
			continue
		}
		st.stmt = stmt
		s.prepared = append(s.prepared, st)
	}
	s.unprepared = s.unprepared[:0]
}

func (s *Store) closeStatements() {
	for _, st := range s.prepared {
		st.stmt.Close()
		st.stmt = nil
	}
	s.prepared = nil
}
