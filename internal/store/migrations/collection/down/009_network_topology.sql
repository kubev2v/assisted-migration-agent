DROP TABLE IF EXISTS vsc_vmk;
DROP TABLE IF EXISTS vswitch;

ALTER TABLE dvswitch DROP COLUMN IF EXISTS "Max MTU";
ALTER TABLE dvswitch DROP COLUMN IF EXISTS "Object ID";
ALTER TABLE dvswitch DROP COLUMN IF EXISTS "Switch";

-- Keep vport and vhost's source UUID, which may already contain collected data.
ALTER TABLE vport DROP COLUMN IF EXISTS "Key";

ALTER TABLE dvport DROP COLUMN IF EXISTS "Switch ID";
ALTER TABLE dvport DROP COLUMN IF EXISTS "Key";
ALTER TABLE dvport DROP COLUMN IF EXISTS "Object ID";

ALTER TABLE vnetwork DROP COLUMN IF EXISTS "Port Group Type";
ALTER TABLE vnetwork DROP COLUMN IF EXISTS "Port Group ID";
