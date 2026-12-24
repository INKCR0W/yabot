CREATE TABLE ad_passed (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
) WITHOUT ROWID;
CREATE INDEX ad_passed_user ON ad_passed (user_id);

CREATE TABLE ad_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    sent_at INTEGER NOT NULL,
    name TEXT NOT NULL,
    username TEXT NOT NULL,
    text TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('ad', 'adult', 'unsure')),
    source TEXT NOT NULL CHECK (source IN ('model', 'review')),
    message_state TEXT NOT NULL CHECK (message_state IN ('kept', 'deleted', 'failed')),
    member_state TEXT NOT NULL CHECK (member_state IN ('none', 'banned', 'failed')),
    dismissed INTEGER NOT NULL DEFAULT 0,
    handled_by INTEGER NOT NULL DEFAULT 0,
    UNIQUE (chat_id, message_id)
);
CREATE INDEX ad_records_chat ON ad_records (chat_id, sent_at, id);
CREATE INDEX ad_records_user ON ad_records (user_id);
CREATE INDEX ad_records_sent_at ON ad_records (sent_at);
CREATE INDEX ad_records_handler ON ad_records (handled_by) WHERE handled_by > 0;
