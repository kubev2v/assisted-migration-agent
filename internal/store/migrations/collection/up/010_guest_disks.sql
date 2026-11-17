-- Match the parser-owned schema for retained collections.
CREATE TABLE IF NOT EXISTS vpartition (
    "VM ID" VARCHAR,
    "Disk Path" VARCHAR,
    "Filesystem Type" VARCHAR,
    "Capacity MiB" BIGINT,
    "Free MiB" BIGINT
);
