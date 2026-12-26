-- Records of stickers hold the title of the sticker set as text, and those of contacts the name.
ALTER TABLE ad_records ADD COLUMN content TEXT NOT NULL DEFAULT 'text' CHECK (content IN ('text', 'sticker', 'contact'));
