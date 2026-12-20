-- Migration 32: add lifecycle status, optional title, supersession, verification timestamp,
-- plan/analysis categories, and weighted search_vector covering key, title, tags, and content.

ALTER TABLE insights
    DROP CONSTRAINT IF EXISTS insights_category_check,
    DROP CONSTRAINT IF EXISTS insights_category_valid;

ALTER TABLE insights
    ADD CONSTRAINT insights_category_valid
        CHECK (category IN ('fact', 'decision', 'insight', 'preference', 'context', 'general', 'plan', 'analysis')),
    ADD COLUMN title TEXT
        CONSTRAINT insights_title_valid CHECK (title IS NULL OR (char_length(title) BETWEEN 1 AND 200)),
    ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
        CONSTRAINT insights_status_valid CHECK (status IN ('active', 'archived', 'superseded')),
    ADD COLUMN superseded_by TEXT
        CONSTRAINT insights_superseded_by_valid CHECK (superseded_by IS NULL OR (status = 'superseded' AND char_length(superseded_by) > 0)),
    ADD COLUMN verified_at TIMESTAMPTZ NOT NULL DEFAULT now();

UPDATE insights SET verified_at = updated_at;

ALTER TABLE insight_revisions
    DROP CONSTRAINT IF EXISTS insight_revisions_category_valid;

ALTER TABLE insight_revisions
    ADD CONSTRAINT insight_revisions_category_valid
        CHECK (category IN ('fact', 'decision', 'insight', 'preference', 'context', 'general', 'plan', 'analysis')),
    ADD COLUMN title TEXT,
    ADD COLUMN status TEXT NOT NULL DEFAULT 'active'
        CONSTRAINT insight_revisions_status_valid CHECK (status IN ('active', 'archived', 'superseded')),
    ADD COLUMN superseded_by TEXT
        CONSTRAINT insight_revisions_superseded_by_valid CHECK (superseded_by IS NULL OR (status = 'superseded' AND char_length(superseded_by) > 0));

ALTER TABLE insights
    DROP COLUMN IF EXISTS search_vector;

ALTER TABLE insights
    ADD COLUMN search_vector TSVECTOR
        GENERATED ALWAYS AS (
            setweight(to_tsvector('english', translate(COALESCE(key, ''), '-_/.', '    ')), 'A') ||
            setweight(to_tsvector('english', COALESCE(title, '')), 'A') ||
            setweight(to_tsvector('english', immutable_text_array_to_string(tags)), 'B') ||
            setweight(to_tsvector('english', content), 'C')
        ) STORED;

INSERT INTO schema_migrations (version) VALUES (32) ON CONFLICT DO NOTHING;
