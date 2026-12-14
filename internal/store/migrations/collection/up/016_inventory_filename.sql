-- Record the original RVTools workbook name on the subset inventory it produced.
-- Stays NULL for collections created before filenames were tracked.
ALTER TABLE IF EXISTS inventory ADD COLUMN IF NOT EXISTS filename VARCHAR;
