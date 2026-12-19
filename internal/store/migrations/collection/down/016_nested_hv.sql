-- The parser may have populated nested_hv before this migration. Older agents
-- can leave it in place, and DuckDB blocks dropping it while foreign keys reference vinfo.
SELECT 1;
