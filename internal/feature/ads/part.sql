ALTER TABLE ad_records ADD COLUMN part TEXT NOT NULL DEFAULT 'text' CHECK (part IN ('text', 'name', 'bio'));
