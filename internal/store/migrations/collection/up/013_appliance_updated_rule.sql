-- Rules waiting to be detected again. One row is one detection request; the id
-- gives the queue its order and lets a pop target a single row.
CREATE SEQUENCE IF NOT EXISTS appliance_rules_detect_seq START 1;

CREATE TABLE IF NOT EXISTS appliance_rules_detect (
    id INTEGER PRIMARY KEY DEFAULT nextval('appliance_rules_detect_seq'),
    rule_id INTEGER NOT NULL
);
