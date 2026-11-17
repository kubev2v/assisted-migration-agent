-- The parser may have created vpartition and collected rows before this
-- migration was applied; dropping it could destroy collected data, so it stays.
SELECT 1;
