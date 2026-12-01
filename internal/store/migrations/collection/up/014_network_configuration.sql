-- Existing collections have no connection or policy records until recollected.
CREATE TABLE IF NOT EXISTS physical_nic_connections (
    "Host ID" VARCHAR,
    "NIC" VARCHAR,
    "Switch" VARCHAR,
    "Switch ID" VARCHAR,
    "Switch Type" VARCHAR,
    "Uplink" VARCHAR,
    "Uplink Port Key" VARCHAR,
    "Uplink Port Group Key" VARCHAR
);

CREATE TABLE IF NOT EXISTS host_network_policies (
    "Host ID" VARCHAR,
    "Switch" VARCHAR,
    "Switch ID" VARCHAR,
    "Switch Type" VARCHAR,
    "Port Group" VARCHAR,
    "Port Group ID" VARCHAR,
    "Teaming" JSON,
    "LACP" JSON
);
