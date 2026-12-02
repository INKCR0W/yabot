CREATE TABLE guard_sessions (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    query_id TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('presenting', 'presented', 'verifying', 'deciding')),
    attempts INTEGER NOT NULL,
    opened INTEGER NOT NULL,
    req_date INTEGER NOT NULL,
    update_id INTEGER NOT NULL,
    recv_at INTEGER NOT NULL,
    present_by INTEGER NOT NULL,
    deadline INTEGER,
    decision TEXT NOT NULL,
    reason TEXT NOT NULL,
    deciding_since INTEGER,
    p0_ambiguous INTEGER NOT NULL,
    seq INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
);

CREATE INDEX guard_sessions_user_id ON guard_sessions (user_id);

CREATE TABLE guard_history (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    query_hash BLOB NOT NULL,
    req_date INTEGER NOT NULL,
    update_id INTEGER NOT NULL,
    result TEXT NOT NULL,
    reason TEXT NOT NULL,
    recv_at INTEGER NOT NULL,
    deadline INTEGER,
    deciding_since INTEGER,
    closed_at INTEGER NOT NULL
);

CREATE INDEX guard_history_closed_at ON guard_history (closed_at);
CREATE INDEX guard_history_chat_id ON guard_history (chat_id);
CREATE INDEX guard_history_user_id ON guard_history (user_id);
