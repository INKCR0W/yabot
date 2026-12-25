ALTER TABLE ad_records ADD COLUMN bio TEXT NOT NULL DEFAULT '';

CREATE TABLE ad_exempt (
    chat_id INTEGER NOT NULL,
    user_id INTEGER NOT NULL,
    PRIMARY KEY (chat_id, user_id)
) WITHOUT ROWID;
CREATE INDEX ad_exempt_user ON ad_exempt (user_id);
INSERT INTO ad_exempt SELECT DISTINCT chat_id, user_id FROM ad_passed JOIN ad_records USING (chat_id, user_id) WHERE dismissed = 1;
DROP TABLE ad_passed;
