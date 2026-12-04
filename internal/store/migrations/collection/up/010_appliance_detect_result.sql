-- Detection results are a snapshot: rule columns repeat on every condition row,
-- and a condition is referenced by name because (rule_id, name) is unique in
-- rule_conditions. Neither the rule nor the condition is a foreign key, since
-- rules live in the main database and may change after a detection run.
CREATE TABLE IF NOT EXISTS appliance_results (
    vm_id VARCHAR NOT NULL,
    vm_name VARCHAR NOT NULL,
    rule_id INTEGER NOT NULL,
    rule_name VARCHAR NOT NULL,
    rule_vendor VARCHAR NOT NULL,
    rule_category VARCHAR NOT NULL,
    rule_confidence UTINYINT NOT NULL,
    rule_osv_verdict UTINYINT NOT NULL,
    condition_name VARCHAR NOT NULL,
    condition_description VARCHAR NOT NULL,
    condition_result UTINYINT NOT NULL,
    vm_value VARCHAR NOT NULL,
    computed_confidence UTINYINT NOT NULL,
    result UTINYINT NOT NULL,
    UNIQUE(vm_id,rule_id,condition_name)
);
