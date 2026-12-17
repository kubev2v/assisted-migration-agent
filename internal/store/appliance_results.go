package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	sq "github.com/Masterminds/squirrel"
	"github.com/duckdb/duckdb-go/v2"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
)

const (
	// Detection results are a snapshot of one run and live in two tables: the
	// verdict of a (vm, rule) pair, and the evidence of every condition the rule
	// evaluated. Rules are in the main database, so rule_id is a snapshot
	// reference with no foreign key behind it.
	applianceRuleResultsTable      = "appliance_rule_results"
	applianceConditionResultsTable = "appliance_condition_results"

	resultsColVMID                 = "vm_id"
	resultsColVMName               = "vm_name"
	resultsColRuleID               = "rule_id"
	resultsColRuleName             = "rule_name"
	resultsColRuleVendor           = "rule_vendor"
	resultsColRuleCategory         = "rule_category"
	resultsColRuleKind             = "rule_kind"
	resultsColRuleMinMatched       = "rule_min_matched"
	resultsColRuleConfidence       = "rule_confidence"
	resultsColRuleOsvVerdict       = "rule_osv_verdict"
	resultsColResult               = "result"
	resultsColComputedConfidence   = "computed_confidence"
	resultsColMatchedConditions    = "matched_conditions"
	resultsColTotalConditions      = "total_conditions"
	resultsColConditionName        = "condition_name"
	resultsColConditionDescription = "condition_description"
	resultsColConditionTier        = "condition_tier"
	resultsColConditionResult      = "condition_result"
	resultsColVMValue              = "vm_value"

	// The counts of one VM are flattened into columns named after the fields the
	// API filters and sorts on.
	summaryColVMID               = "vm_id"
	summaryColVMName             = "vm_name"
	summaryColTotalRuleCount     = "total_rule_count"
	summaryColMatchingRuleCount  = "matching_rule_count"
	summaryColUnmatchedRuleCount = "unmatched_rule_count"
	summaryColMissingRuleCount   = "missing_data_rule_count"
	summaryColSkippedRuleCount   = "skipped_rule_count"

	// The appliances of a page are one row per rule, named after the fields the
	// API filters and sorts on.
	applianceColRuleID         = "rule_id"
	applianceColRuleName       = "rule_name"
	applianceColRuleVendor     = "rule_vendor"
	applianceColRuleCategory   = "rule_category"
	applianceColRuleOsvVerdict = "rule_osv_verdict"
	applianceColConfidence     = "max_confidence"
	applianceColVMCount        = "vm_count"
)

// applianceConditionResultRow is one (vm, rule, condition) evidence row prepared
// for insertion.
type applianceConditionResultRow struct {
	VMID                 string
	RuleID               int64
	ConditionName        string
	ConditionDescription string
	ConditionTier        int
	ConditionStatus      int
	VMValue              string
}

// ApplianceResultsStore owns the detection snapshot, which lives in the
// collection database: one row per (vm, rule) verdict plus one row per condition
// the rule evaluated.
type ApplianceResultsStore struct {
	db QueryInterceptor
}

func NewApplianceResultsStore(db QueryInterceptor) *ApplianceResultsStore {
	return &ApplianceResultsStore{db: db}
}

// NewApplianceResultAppenders opens the rule and condition appenders in that
// order. The caller closes both handles.
func (s *ApplianceResultsStore) NewResultAppenders(conn *duckdb.Conn) (*duckdb.Appender, *duckdb.Appender, error) {
	rules, err := duckdb.NewAppenderFromConn(conn, "main", applianceRuleResultsTable)
	if err != nil {
		return nil, nil, fmt.Errorf("opening appliance rule appender: %w", err)
	}

	conditions, err := duckdb.NewAppenderFromConn(conn, "main", applianceConditionResultsTable)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("opening appliance condition appender: %w", err), rules.Close())
	}

	return rules, conditions, nil
}

// ListResults returns one entry per (vm, rule) pair with the conditions the rule
// evaluated. A pair that did not run comes back with no conditions and
// models.SkippedStatus.
//
// The filter selects pairs, so it references the rule columns, unqualified, and
// never trims the conditions of a pair that survives. Ordering defaults to the
// VM, then the rule name; opts are applied before that default.
func (s *ApplianceResultsStore) ListResults(ctx context.Context, filter sq.Sqlizer, opts ...ListOption) ([]models.DetectionResult, error) {
	conditionsQuery, args, err := sq.Select(
		resultsColVMID,
		resultsColRuleID,
		`list(struct_pack(
	condition_name := condition_name,
	condition_description := condition_description,
	condition_tier := condition_tier,
	condition_result := condition_result,
	vm_value := vm_value
) ORDER BY condition_tier, condition_name) AS conditions`,
	).From(applianceConditionResultsTable).
		GroupBy(resultsColVMID, resultsColRuleID).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("building appliance conditions query: %w", err)
	}

	builder := sq.Select(
		"r."+resultsColVMID,
		"r."+resultsColVMName,
		"r."+resultsColRuleID,
		"r."+resultsColRuleName,
		"r."+resultsColRuleVendor,
		"r."+resultsColRuleCategory,
		"r."+resultsColRuleKind,
		"r."+resultsColRuleMinMatched,
		"r."+resultsColRuleConfidence,
		"r."+resultsColRuleOsvVerdict,
		"r."+resultsColComputedConfidence,
		"r."+resultsColResult,
		"c.conditions",
	).From(applianceRuleResultsTable + " r").
		LeftJoin("(" + conditionsQuery + ") c ON c." + resultsColVMID + " = r." + resultsColVMID +
			" AND c." + resultsColRuleID + " = r." + resultsColRuleID)

	if filter != nil {
		builder = builder.Where(filter)
	}

	for _, opt := range opts {
		builder = opt(builder)
	}

	query, placeholderArgs, err := builder.
		OrderBy("r."+resultsColVMID, "r."+resultsColRuleName, "r."+resultsColRuleID).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("building appliance results query: %w", err)
	}

	args = append(args, placeholderArgs...)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying appliance results: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []models.DetectionResult
	for rows.Next() {
		var (
			vmID, vmName, ruleName, ruleVendor, ruleCategory string
			ruleID                                           int64
			ruleKind, ruleMinMatched                         int
			ruleConfidence, ruleOsvVerdict                   int
			computedConfidence, status                       int
			conditions                                       applianceResultConditions
		)

		err := rows.Scan(
			&vmID,
			&vmName,
			&ruleID,
			&ruleName,
			&ruleVendor,
			&ruleCategory,
			&ruleKind,
			&ruleMinMatched,
			&ruleConfidence,
			&ruleOsvVerdict,
			&computedConfidence,
			&status,
			&conditions,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning appliance result: %w", err)
		}

		results = append(results, models.DetectionResult{
			VirtualMachineID:   vmID,
			VirtualMachineName: vmName,
			RuleID:             ruleID,
			RuleName:           ruleName,
			RuleVendor:         ruleVendor,
			RuleCategory:       ruleCategory,
			RuleKind:           models.RuleKind(ruleKind),
			RuleMinMatches:     ruleMinMatched,
			RuleOsvVerdict:     models.OsvVerdict(ruleOsvVerdict),
			RuleConfidence:     models.ConfidenceLevel(ruleConfidence),
			Confidence:         models.ConfidenceLevel(computedConfidence),
			Status:             models.StatusType(status),
			Conditions:         conditions,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating appliance results: %w", err)
	}

	return results, nil
}

// applianceAggregatesQuery groups the snapshot rows into appliances, one row per
// rule. The rule columns are part of the group because a rule has the same
// attributes in every VM row, while the confidence is the best one among the
// VMs that matched.
var applianceAggregatesQuery = sq.Select(
	"r."+resultsColRuleID,
	"r."+resultsColRuleName,
	"r."+resultsColRuleVendor,
	"r."+resultsColRuleCategory,
	"r."+resultsColRuleOsvVerdict,
	"max(r."+resultsColComputedConfidence+") AS "+applianceColConfidence,
	"count(*) AS "+applianceColVMCount,
).From(applianceRuleResultsTable+" r").
	GroupBy(
		"r."+resultsColRuleID,
		"r."+resultsColRuleName,
		"r."+resultsColRuleVendor,
		"r."+resultsColRuleCategory,
		"r."+resultsColRuleOsvVerdict,
	)

// ListAppliances returns list of appliances (matched virtual machines).
// This differs from ListResults because only rules with matched vm are returned.
func (s *ApplianceResultsStore) ListAppliances(ctx context.Context, filter sq.Sqlizer, opts ...ListOption) ([]ApplianceAggregate, error) {
	aggregates := applianceAggregatesQuery
	if filter != nil {
		aggregates = aggregates.Where(filter)
	}

	aggregatesQuery, args, err := aggregates.ToSql()
	if err != nil {
		return nil, fmt.Errorf("building appliance aggregates query: %w", err)
	}

	builder := sq.Select(
		"s."+applianceColRuleID,
		"s."+applianceColRuleName,
		"s."+applianceColRuleVendor,
		"s."+applianceColRuleCategory,
		"s."+applianceColRuleOsvVerdict,
		"s."+applianceColConfidence,
		"s."+applianceColVMCount,
	).From("(" + aggregatesQuery + ") s")

	for _, opt := range opts {
		builder = opt(builder)
	}

	// rule_id breaks ties so a page boundary stays stable for appliances with
	// equal values on the sorted field.
	pageQuery, pageArgs, err := builder.OrderBy("s." + applianceColRuleID).ToSql()
	if err != nil {
		return nil, fmt.Errorf("building appliance aggregates page query: %w", err)
	}

	args = append(args, pageArgs...)

	rows, err := s.db.QueryContext(ctx, pageQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("querying appliance aggregates: %w", err)
	}

	var appliances []ApplianceAggregate
	for rows.Next() {
		var appliance ApplianceAggregate

		err := rows.Scan(
			&appliance.RuleID,
			&appliance.Name,
			&appliance.Vendor,
			&appliance.Category,
			&appliance.OsvVerdict,
			&appliance.Confidence,
			&appliance.VMCount,
		)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scanning appliance aggregate: %w", err)
		}

		appliances = append(appliances, appliance)
	}

	iterErr := rows.Err()
	_ = rows.Close()

	if iterErr != nil {
		return nil, fmt.Errorf("iterating appliance aggregates: %w", iterErr)
	}

	if len(appliances) == 0 {
		return appliances, nil
	}

	ruleIDs := make([]int64, 0, len(appliances))
	positions := make(map[int64]int, len(appliances))

	for index, appliance := range appliances {
		ruleIDs = append(ruleIDs, appliance.RuleID)
		positions[appliance.RuleID] = index
	}

	vms := sq.Select(
		"r."+resultsColRuleID,
		"r."+resultsColVMID,
		"r."+resultsColVMName,
		"r."+resultsColComputedConfidence,
	).From(applianceRuleResultsTable + " r").
		Where(sq.Eq{"r." + resultsColRuleID: ruleIDs})

	if filter != nil {
		vms = vms.Where(filter)
	}

	vmsQuery, vmsArgs, err := vms.OrderBy(
		"r."+resultsColRuleID,
		"r."+resultsColVMName,
		"r."+resultsColVMID,
	).ToSql()
	if err != nil {
		return nil, fmt.Errorf("building appliance VMs query: %w", err)
	}

	vmRows, err := s.db.QueryContext(ctx, vmsQuery, vmsArgs...)
	if err != nil {
		return nil, fmt.Errorf("querying appliance VMs: %w", err)
	}
	defer func() { _ = vmRows.Close() }()

	for vmRows.Next() {
		var (
			ruleID int64
			vm     ApplianceVM
		)

		err := vmRows.Scan(&ruleID, &vm.VMID, &vm.VMName, &vm.Confidence)
		if err != nil {
			return nil, fmt.Errorf("scanning appliance VM: %w", err)
		}

		position, seen := positions[ruleID]
		if !seen {
			continue
		}

		appliances[position].VMs = append(appliances[position].VMs, vm)
	}

	if err := vmRows.Err(); err != nil {
		return nil, fmt.Errorf("iterating appliance VMs: %w", err)
	}

	return appliances, nil
}

// CountAppliances returns how many appliances the filter selects, so the caller
// can turn a page into a page count.
func (s *ApplianceResultsStore) CountAppliances(ctx context.Context, filter sq.Sqlizer) (int, error) {
	aggregates := applianceAggregatesQuery
	if filter != nil {
		aggregates = aggregates.Where(filter)
	}

	aggregatesQuery, args, err := aggregates.ToSql()
	if err != nil {
		return 0, fmt.Errorf("building appliance aggregates query: %w", err)
	}

	query, placeholderArgs, err := sq.Select("count(*)").From("(" + aggregatesQuery + ") s").ToSql()
	if err != nil {
		return 0, fmt.Errorf("building appliance count query: %w", err)
	}

	args = append(args, placeholderArgs...)

	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting appliances: %w", err)
	}

	return total, nil
}

// WithApplianceSort orders the appliances by a rule attribute, by the best
// confidence of their VMs or by their VM count. It applies to ListAppliances,
// which exposes the grouped rows as s, and ignores fields it does not know.
func WithApplianceSort(sorts []SortParam) ListOption {
	columns := map[string]string{
		"name":               "s." + applianceColRuleName,
		"vendor":             "s." + applianceColRuleVendor,
		"category":           "s." + applianceColRuleCategory,
		"confidence":         "s." + applianceColConfidence,
		"vmCount":            "s." + applianceColVMCount,
		"ruleId":             "s." + applianceColRuleID,
		"migrationReadiness": "CASE s." + applianceColRuleOsvVerdict + " WHEN 2 THEN 0 WHEN 1 THEN 1 WHEN 0 THEN 2 ELSE 3 END",
	}

	return func(b sq.SelectBuilder) sq.SelectBuilder {
		for _, sort := range sorts {
			column, ok := columns[sort.Field]
			if !ok {
				continue
			}

			direction := "ASC"
			if sort.Desc {
				direction = "DESC"
			}

			b = b.OrderBy(column + " " + direction)
		}

		return b
	}
}

// ruleEvaluationCountsQuery counts the rule verdicts of every virtual machine,
// one row per VM. A VM without results still appears, with every count at zero.
//
// The verdict values match the migration: 1 matched, 2 did_not_match,
// 3 data_unavailable, 4 skipped. They are disjoint, so the counts add up to the
// total.
var ruleEvaluationCountsQuery = sq.Select(
	`v."VM ID" AS `+summaryColVMID,
	`COALESCE(v."VM", '') AS `+summaryColVMName,
	`count(r.`+resultsColRuleID+`) AS `+summaryColTotalRuleCount,
	`count(r.`+resultsColRuleID+`) FILTER (WHERE r.`+resultsColResult+` = 1) AS `+summaryColMatchingRuleCount,
	`count(r.`+resultsColRuleID+`) FILTER (WHERE r.`+resultsColResult+` = 2) AS `+summaryColUnmatchedRuleCount,
	`count(r.`+resultsColRuleID+`) FILTER (WHERE r.`+resultsColResult+` = 3) AS `+summaryColMissingRuleCount,
	`count(r.`+resultsColRuleID+`) FILTER (WHERE r.`+resultsColResult+` = 4) AS `+summaryColSkippedRuleCount,
).From("vinfo v").
	LeftJoin(applianceRuleResultsTable + " r ON r." + resultsColVMID + ` = v."VM ID"`).
	GroupBy("ALL")

// ListRuleEvaluationSummaries returns the rule verdict counts of each virtual
// machine, one row per VM.
//
// The counts are aggregated in a derived table, so the filter is a plain WHERE
// over the counted columns, and ordering and pagination run on the same columns.
func (s *ApplianceResultsStore) ListRuleEvaluationSummaries(ctx context.Context, filter sq.Sqlizer, opts ...ListOption) ([]models.RuleEvaluationSummary, error) {
	countsQuery, args, err := ruleEvaluationCountsQuery.ToSql()
	if err != nil {
		return nil, fmt.Errorf("building rule evaluation counts query: %w", err)
	}

	builder := sq.Select(
		"s."+summaryColVMID,
		"s."+summaryColVMName,
		"s."+summaryColTotalRuleCount,
		"s."+summaryColMatchingRuleCount,
		"s."+summaryColUnmatchedRuleCount,
		"s."+summaryColMissingRuleCount,
		"s."+summaryColSkippedRuleCount,
	).From("(" + countsQuery + ") s")

	if filter != nil {
		builder = builder.Where(filter)
	}

	for _, opt := range opts {
		builder = opt(builder)
	}

	// vm_id breaks ties so a page boundary stays stable for rows with equal counts.
	query, placeholderArgs, err := builder.OrderBy("s." + summaryColVMID).ToSql()
	if err != nil {
		return nil, fmt.Errorf("building rule evaluation summaries query: %w", err)
	}

	args = append(args, placeholderArgs...)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying rule evaluation summaries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var summaries []models.RuleEvaluationSummary
	for rows.Next() {
		var summary models.RuleEvaluationSummary

		err := rows.Scan(
			&summary.VirtualMachineID,
			&summary.VirtualMachineName,
			&summary.TotalRuleCount,
			&summary.MatchingRuleCount,
			&summary.UnmatchedRuleCount,
			&summary.MissingDataRuleCount,
			&summary.SkippedRuleCount,
		)
		if err != nil {
			return nil, fmt.Errorf("scanning rule evaluation summary: %w", err)
		}

		summaries = append(summaries, summary)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating rule evaluation summaries: %w", err)
	}

	return summaries, nil
}

// CountRuleEvaluationSummaries returns how many VMs the filter selects, for the
// pagination total.
func (s *ApplianceResultsStore) CountRuleEvaluationSummaries(ctx context.Context, filter sq.Sqlizer) (int, error) {
	countsQuery, args, err := ruleEvaluationCountsQuery.ToSql()
	if err != nil {
		return 0, fmt.Errorf("building rule evaluation counts query: %w", err)
	}

	builder := sq.Select("count(*)").From("(" + countsQuery + ") s")
	if filter != nil {
		builder = builder.Where(filter)
	}

	query, placeholderArgs, err := builder.ToSql()
	if err != nil {
		return 0, fmt.Errorf("building rule evaluation summaries count query: %w", err)
	}

	args = append(args, placeholderArgs...)

	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("counting rule evaluation summaries: %w", err)
	}

	return total, nil
}

// InsertResults writes the detection snapshot: one rule row per (vm, rule) pair
// and one condition row per condition the rule evaluated.
//
// A rule that did not run is stored as a rule row with no conditions and
// total_conditions = 0, which is what lets the counts be read from the snapshot
// alone instead of being reconciled with the rules table.
//
// The method is not atomic on its own and does not clear the tables: duplicates
// are dropped by ON CONFLICT DO NOTHING, so a snapshot written on top of an
// existing one keeps the rows already stored, while callers that want a fresh
// snapshot call ClearResults first and run both in one transaction.
func (s *ApplianceResultsStore) InsertResults(ctx context.Context, results []models.DetectionResult) error {
	if len(results) == 0 {
		return nil
	}

	// Sorting indices keeps each VM together for zonemap pruning without
	// reordering the caller's results.
	resultOrder := make([]int, len(results))
	for i := range resultOrder {
		resultOrder[i] = i
	}

	slices.SortFunc(resultOrder, func(a, b int) int {
		byVM := strings.Compare(results[a].VirtualMachineID, results[b].VirtualMachineID)
		if byVM != 0 {
			return byVM
		}

		return cmp.Compare(results[a].RuleID, results[b].RuleID)
	})

	ruleVMIDs := make([]string, len(results))
	ruleVMNames := make([]string, len(results))
	ruleIDs := make([]int64, len(results))
	ruleNames := make([]string, len(results))
	ruleVendors := make([]string, len(results))
	ruleCategories := make([]string, len(results))
	ruleKinds := make([]int32, len(results))
	ruleMinMatched := make([]int64, len(results))
	ruleConfidences := make([]int32, len(results))
	ruleOsvVerdicts := make([]int32, len(results))
	ruleStatuses := make([]int32, len(results))
	computedConfidences := make([]int32, len(results))
	matchedConditions := make([]int64, len(results))
	totalConditions := make([]int64, len(results))
	conditionRows := make([]applianceConditionResultRow, 0, len(results))

	for i, index := range resultOrder {
		result := &results[index]

		ruleVMIDs[i] = result.VirtualMachineID
		ruleVMNames[i] = result.VirtualMachineName
		ruleIDs[i] = result.RuleID
		ruleNames[i] = result.RuleName
		ruleVendors[i] = result.RuleVendor
		ruleCategories[i] = result.RuleCategory
		ruleKinds[i] = int32(uint8(result.RuleKind))
		ruleMinMatched[i] = int64(result.RuleMinMatches)
		ruleConfidences[i] = int32(uint8(result.RuleConfidence))
		ruleOsvVerdicts[i] = int32(uint8(result.RuleOsvVerdict))
		ruleStatuses[i] = int32(uint8(result.Status))
		computedConfidences[i] = int32(uint8(result.Confidence))
		totalConditions[i] = int64(len(result.Conditions))

		for _, condition := range result.Conditions {
			if condition.Status == models.MatchedStatus {
				matchedConditions[i]++
			}

			vmValue, err := json.Marshal(condition.VMValue)
			if err != nil {
				return fmt.Errorf("marshaling vm value for vm %s rule %d condition %s: %w", result.VirtualMachineID, result.RuleID, condition.Name, err)
			}

			conditionRows = append(conditionRows, applianceConditionResultRow{
				VMID:                 result.VirtualMachineID,
				RuleID:               result.RuleID,
				ConditionName:        condition.Name,
				ConditionDescription: condition.Description,
				ConditionTier:        condition.Tier,
				ConditionStatus:      int(condition.Status),
				VMValue:              string(vmValue),
			})
		}
	}

	slices.SortFunc(conditionRows, func(a, b applianceConditionResultRow) int {
		if byVM := strings.Compare(a.VMID, b.VMID); byVM != 0 {
			return byVM
		}

		if byRule := cmp.Compare(a.RuleID, b.RuleID); byRule != 0 {
			return byRule
		}

		return strings.Compare(a.ConditionName, b.ConditionName)
	})

	// Bind one list per column so the statement DuckDB parses stays the same
	// size regardless of the number of rows. The driver binds []uint8 as BLOB.
	ruleValues := sq.Select().
		Column("unnest(?::VARCHAR[])", ruleVMIDs).
		Column("unnest(?::VARCHAR[])", ruleVMNames).
		Column("unnest(?::BIGINT[])", ruleIDs).
		Column("unnest(?::VARCHAR[])", ruleNames).
		Column("unnest(?::VARCHAR[])", ruleVendors).
		Column("unnest(?::VARCHAR[])", ruleCategories).
		Column("unnest(?::INTEGER[])", ruleKinds).
		Column("unnest(?::BIGINT[])", ruleMinMatched).
		Column("unnest(?::INTEGER[])", ruleConfidences).
		Column("unnest(?::INTEGER[])", ruleOsvVerdicts).
		Column("unnest(?::INTEGER[])", ruleStatuses).
		Column("unnest(?::INTEGER[])", computedConfidences).
		Column("unnest(?::BIGINT[])", matchedConditions).
		Column("unnest(?::BIGINT[])", totalConditions)

	ruleBuilder := sq.Insert(applianceRuleResultsTable).Columns(
		resultsColVMID,
		resultsColVMName,
		resultsColRuleID,
		resultsColRuleName,
		resultsColRuleVendor,
		resultsColRuleCategory,
		resultsColRuleKind,
		resultsColRuleMinMatched,
		resultsColRuleConfidence,
		resultsColRuleOsvVerdict,
		resultsColResult,
		resultsColComputedConfidence,
		resultsColMatchedConditions,
		resultsColTotalConditions,
	).Select(ruleValues)

	query, args, err := ruleBuilder.Suffix("ON CONFLICT DO NOTHING").ToSql()
	if err != nil {
		return fmt.Errorf("building appliance rule results insert: %w", err)
	}

	_, err = s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("inserting appliance rule results: %w", err)
	}

	if len(conditionRows) == 0 {
		return nil
	}

	conditionVMIDs := make([]string, len(conditionRows))
	conditionRuleIDs := make([]int64, len(conditionRows))
	conditionNames := make([]string, len(conditionRows))
	conditionDescriptions := make([]string, len(conditionRows))
	conditionTiers := make([]int32, len(conditionRows))
	conditionStatuses := make([]int32, len(conditionRows))
	vmValues := make([]string, len(conditionRows))

	for i, row := range conditionRows {
		conditionVMIDs[i] = row.VMID
		conditionRuleIDs[i] = row.RuleID
		conditionNames[i] = row.ConditionName
		conditionDescriptions[i] = row.ConditionDescription
		conditionTiers[i] = int32(uint8(row.ConditionTier))
		conditionStatuses[i] = int32(uint8(row.ConditionStatus))
		vmValues[i] = row.VMValue
	}

	conditionValues := sq.Select().
		Column("unnest(?::VARCHAR[])", conditionVMIDs).
		Column("unnest(?::BIGINT[])", conditionRuleIDs).
		Column("unnest(?::VARCHAR[])", conditionNames).
		Column("unnest(?::VARCHAR[])", conditionDescriptions).
		Column("unnest(?::INTEGER[])", conditionTiers).
		Column("unnest(?::INTEGER[])", conditionStatuses).
		Column("unnest(?::VARCHAR[])", vmValues)

	conditionBuilder := sq.Insert(applianceConditionResultsTable).Columns(
		resultsColVMID,
		resultsColRuleID,
		resultsColConditionName,
		resultsColConditionDescription,
		resultsColConditionTier,
		resultsColConditionResult,
		resultsColVMValue,
	).Select(conditionValues)

	query, args, err = conditionBuilder.Suffix("ON CONFLICT DO NOTHING").ToSql()
	if err != nil {
		return fmt.Errorf("building appliance condition results insert: %w", err)
	}

	_, err = s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("inserting appliance condition results: %w", err)
	}

	return nil
}

// InsertResultsWithAppender writes a collector batch to the caller's appenders.
func (s *ApplianceResultsStore) InsertResultsWithAppender(rules, conditions *duckdb.Appender, results []models.DetectionResult) error {
	for _, result := range results {
		matchedConditions := 0
		for _, condition := range result.Conditions {
			if condition.Status == models.MatchedStatus {
				matchedConditions++
			}

			vmValue, err := json.Marshal(condition.VMValue)
			if err != nil {
				return fmt.Errorf("marshaling vm value for vm %s rule %d condition %s: %w", result.VirtualMachineID, result.RuleID, condition.Name, err)
			}

			err = conditions.AppendRow(
				result.VirtualMachineID,
				result.RuleID,
				condition.Name,
				condition.Description,
				uint8(condition.Tier),
				uint8(condition.Status),
				string(vmValue),
			)
			if err != nil {
				return fmt.Errorf("appending appliance condition result: %w", err)
			}
		}

		err := rules.AppendRow(
			result.VirtualMachineID,
			result.VirtualMachineName,
			result.RuleID,
			result.RuleName,
			result.RuleVendor,
			result.RuleCategory,
			uint8(result.RuleKind),
			result.RuleMinMatches,
			uint8(result.RuleConfidence),
			uint8(result.RuleOsvVerdict),
			uint8(result.Status),
			uint8(result.Confidence),
			matchedConditions,
			len(result.Conditions),
		)
		if err != nil {
			return fmt.Errorf("appending appliance rule result: %w", err)
		}
	}

	return nil
}

// DeleteResults removes every detection row of one rule. Conditions are
// deleted before the rule rows they belong to. It is idempotent.
func (s *ApplianceResultsStore) DeleteResults(ctx context.Context, ruleID int64) error {
	for _, table := range []string{applianceConditionResultsTable, applianceRuleResultsTable} {
		query, args, err := sq.Delete(table).Where(sq.Eq{resultsColRuleID: ruleID}).ToSql()
		if err != nil {
			return fmt.Errorf("building delete %s query: %w", table, err)
		}

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("deleting %s: %w", table, err)
		}
	}

	return nil
}

// ClearResults removes every detection row. It is idempotent.
//
// Conditions are deleted before the rules they belong to so the snapshot can
// never be left with evidence that no longer has a verdict.
func (s *ApplianceResultsStore) ClearResults(ctx context.Context) error {
	for _, table := range []string{applianceConditionResultsTable, applianceRuleResultsTable} {
		query, args, err := sq.Delete(table).ToSql()
		if err != nil {
			return fmt.Errorf("building clear %s query: %w", table, err)
		}

		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("clearing %s: %w", table, err)
		}
	}

	return nil
}

// WithRuleEvaluationSort orders the summaries by the VM name or by any of the
// counted fields. It applies to ListRuleEvaluationSummaries, which exposes the
// counted rows as s, and ignores fields it does not know.
func WithRuleEvaluationSort(sorts []SortParam) ListOption {
	columns := map[string]string{
		"name":                 summaryColVMName,
		"totalRuleCount":       summaryColTotalRuleCount,
		"matchingRuleCount":    summaryColMatchingRuleCount,
		"unmatchedRuleCount":   summaryColUnmatchedRuleCount,
		"missingDataRuleCount": summaryColMissingRuleCount,
		"skippedRuleCount":     summaryColSkippedRuleCount,
	}

	return func(b sq.SelectBuilder) sq.SelectBuilder {
		for _, sort := range sorts {
			column, ok := columns[sort.Field]
			if !ok {
				continue
			}

			direction := "ASC"
			if sort.Desc {
				direction = "DESC"
			}

			b = b.OrderBy("s." + column + " " + direction)
		}

		return b
	}
}
