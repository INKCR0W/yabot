-- An ad can also be in the channel on the sender's profile. SQLite can only change the constraint by copying the table.
CREATE TABLE ad_records_new (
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
    part TEXT NOT NULL DEFAULT 'text' CHECK (part IN ('text', 'name', 'bio', 'channel')),
    bio TEXT NOT NULL DEFAULT '',
    edited_at INTEGER NOT NULL DEFAULT 0,
    channel TEXT NOT NULL DEFAULT '',
    UNIQUE (chat_id, message_id, edited_at)
);
INSERT INTO ad_records_new SELECT *, '' FROM ad_records;
-- IDs of deleted records are not used again: an open page may still ask for one.
DELETE FROM sqlite_sequence WHERE name = 'ad_records_new';
INSERT INTO sqlite_sequence SELECT 'ad_records_new', seq FROM sqlite_sequence WHERE name = 'ad_records';
DROP TABLE ad_records;
ALTER TABLE ad_records_new RENAME TO ad_records;
CREATE INDEX ad_records_chat ON ad_records (chat_id, sent_at, id);
CREATE INDEX ad_records_user ON ad_records (user_id);
CREATE INDEX ad_records_sent_at ON ad_records (sent_at);
CREATE INDEX ad_records_handler ON ad_records (handled_by) WHERE handled_by > 0;
