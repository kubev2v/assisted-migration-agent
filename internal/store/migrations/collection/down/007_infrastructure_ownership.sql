-- Host ownership and network tables already exist in newer baseline collections.
-- Retain these compatibility repairs rather than discarding existing host inventory.
ALTER TABLE IF EXISTS dvswitch DROP COLUMN IF EXISTS "VI SDK UUID";
ALTER TABLE IF EXISTS vcluster DROP COLUMN IF EXISTS "VI SDK UUID";
ALTER TABLE IF EXISTS vdatastore DROP COLUMN IF EXISTS "VI SDK UUID";
ALTER TABLE IF EXISTS vport DROP COLUMN IF EXISTS "VI SDK UUID";
ALTER TABLE IF EXISTS dvport DROP COLUMN IF EXISTS "VI SDK UUID";

