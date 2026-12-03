CREATE TABLE IF NOT EXISTS vhostmultipath (
    "VI SDK UUID" VARCHAR NOT NULL,
    "Host ID" VARCHAR NOT NULL,
    "LUN ID" VARCHAR NOT NULL,
    "SCSI Disk Key" VARCHAR,
    "Canonical Name" VARCHAR,
    "LUN UUID" VARCHAR,
    "Logical Unit Key" VARCHAR,
    "Logical Unit ID" VARCHAR,
    "Policy" VARCHAR,
    "Preferred Path" VARCHAR,
    "Storage Array Type Policy" VARCHAR,
    "Path Source" VARCHAR,
    "Paths Reported" BOOLEAN NOT NULL,
    PRIMARY KEY ("VI SDK UUID", "Host ID", "LUN ID")
);

CREATE TABLE IF NOT EXISTS vhostpath (
    "VI SDK UUID" VARCHAR NOT NULL,
    "Host ID" VARCHAR NOT NULL,
    "LUN ID" VARCHAR NOT NULL,
    "Path ID" VARCHAR NOT NULL,
    "Path Source" VARCHAR NOT NULL,
    "Path Key" VARCHAR,
    "Path Name" VARCHAR,
    "Path LUN Reference" VARCHAR,
    "HBA Key" VARCHAR,
    "HBA Device" VARCHAR,
    "Path Slot" INTEGER,
    "State" VARCHAR,
    "System State" VARCHAR,
    "Legacy State" VARCHAR,
    "Is Working Path" BOOLEAN,
    "Target Transport" VARCHAR,
    PRIMARY KEY ("VI SDK UUID", "Host ID", "LUN ID", "Path ID")
);

CREATE TABLE IF NOT EXISTS vhostnvme (
    "VI SDK UUID" VARCHAR NOT NULL,
    "Host ID" VARCHAR NOT NULL,
    "Interface Key" VARCHAR NOT NULL,
    "Adapter Key" VARCHAR,
    "Controllers" VARCHAR,
    PRIMARY KEY ("VI SDK UUID", "Host ID", "Interface Key")
);

-- Record the source of newly imported storage rows without assigning an owner
-- to existing rows.
ALTER TABLE IF EXISTS vhba ADD COLUMN IF NOT EXISTS rvtools_source_id VARCHAR;
ALTER TABLE IF EXISTS vhostscsi ADD COLUMN IF NOT EXISTS rvtools_source_id VARCHAR;
