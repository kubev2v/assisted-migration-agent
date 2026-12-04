-- A detection run is a snapshot: the rule columns repeat on every rule row and
-- the rule is not a foreign key, since rules live in the main database and may
-- change after a detection run.
--
-- Every rule considered for a virtual machine is a row, including the rules that
-- did not run. A skipped rule carries no conditions and total_conditions = 0,
-- which is what lets the counts be read from this table alone.
--
-- result and condition_result hold the verdicts the API exposes:
--   1 matched, 2 did_not_match, 3 data_unavailable, 4 skipped
CREATE TABLE IF NOT EXISTS appliance_rule_results (
    vm_id VARCHAR NOT NULL,
    vm_name VARCHAR NOT NULL,
    rule_id INTEGER NOT NULL,
    rule_name VARCHAR NOT NULL,
    rule_vendor VARCHAR NOT NULL,
    rule_category VARCHAR NOT NULL,
    rule_kind UTINYINT NOT NULL,
    rule_min_matched INTEGER NOT NULL,
    rule_confidence UTINYINT NOT NULL,
    rule_osv_verdict UTINYINT NOT NULL,
    result UTINYINT NOT NULL,
    computed_confidence UTINYINT NOT NULL,
    matched_conditions INTEGER NOT NULL,
    total_conditions INTEGER NOT NULL,
    UNIQUE (vm_id, rule_id),
    CHECK (matched_conditions >= 0 AND total_conditions >= 0),
    CHECK (matched_conditions <= total_conditions)
);

-- One row per condition a rule evaluated, keyed by the rule it belongs to.
-- condition_tier repeats the rule's tier so conditions can be read in rule order
-- without joining rule_conditions.
--
-- There are no foreign keys on purpose: DuckDB checks references against
-- committed state, so a parent whose children are deleted in the same
-- transaction fails. Callers delete conditions first.
CREATE TABLE IF NOT EXISTS appliance_condition_results (
    vm_id VARCHAR NOT NULL,
    rule_id INTEGER NOT NULL,
    condition_name VARCHAR NOT NULL,
    condition_description VARCHAR NOT NULL,
    condition_tier UTINYINT NOT NULL,
    condition_result UTINYINT NOT NULL,
    vm_value VARCHAR NOT NULL,
    UNIQUE (vm_id, rule_id, condition_name)
);
