package services

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strconv"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"

	"github.com/kubev2v/assisted-migration-agent/internal/filter"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	"github.com/kubev2v/assisted-migration-agent/pkg/errors"
	pkgfilter "github.com/kubev2v/assisted-migration-agent/pkg/filter"
)

type ApplianceService struct {
	store        *store.Store
	rulesService *ApplianceRulesService
}

// ApplianceListParams selects one page of detected appliances.
type ApplianceListParams struct {
	Expression string
	Sort       []SortField
	Limit      uint64
	Offset     uint64
}

// RuleEvaluationListParams selects one page of the rule verdict counts.
type RuleEvaluationListParams struct {
	Expression string
	Sort       []SortField
	Limit      uint64
	Offset     uint64
}

func NewApplianceService(st *store.Store, rulesService *ApplianceRulesService) (*ApplianceService, error) {
	return &ApplianceService{
		store:        st,
		rulesService: rulesService,
	}, nil
}

// ListMatchedAppliances returns the appliances detection matched, one entry per
// rule, with the VMs running each appliance. The expression narrows the matched
// rows, so a caller can scope the list to the VMs it cares about.
func (s *ApplianceService) ListMatchedAppliances(ctx context.Context, params ApplianceListParams) ([]models.DetectedAppliance, int, error) {
	if params.Expression == "" {
		params.Expression = "result = " + strconv.Itoa(int(models.MatchedStatus))
	} else {
		params.Expression = fmt.Sprintf("(%s) and result = %d", params.Expression, models.MatchedStatus)
	}

	return s.List(ctx, params)
}

// List returns one page of the snapshot rows grouped into appliances, with the
// VMs behind each one, and how many appliances the expression selects in total.
// It runs over every verdict, so a caller that wants only the matched appliances
// asks ListMatchedAppliances.
func (s *ApplianceService) List(ctx context.Context, params ApplianceListParams) ([]models.DetectedAppliance, int, error) {
	var snapshotFilter sq.Sqlizer
	if params.Expression != "" {
		parsed, err := filter.ParseWithApplianceMap([]byte(params.Expression))
		if err != nil {
			return nil, 0, errors.NewInvalidFilterError(params.Expression, err.Error())
		}

		snapshotFilter = parsed
	}

	// Appliances are listed by name unless the caller asks for another order.
	requested := params.Sort
	if len(requested) == 0 {
		requested = []SortField{{Field: "name"}}
	}

	sorts := make([]store.SortParam, 0, len(requested))
	for _, sort := range requested {
		sorts = append(sorts, store.SortParam{Field: sort.Field, Desc: sort.Desc})
	}

	opts := []store.ListOption{store.WithApplianceSort(sorts)}
	if params.Limit > 0 {
		opts = append(opts, store.WithLimit(params.Limit))
	}
	if params.Offset > 0 {
		opts = append(opts, store.WithOffset(params.Offset))
	}

	appliances, err := s.store.ApplianceResults().ListAppliances(ctx, snapshotFilter, opts...)
	if err != nil {
		return nil, 0, err
	}

	total, err := s.store.ApplianceResults().CountAppliances(ctx, snapshotFilter)
	if err != nil {
		return nil, 0, err
	}

	if len(appliances) == 0 {
		return []models.DetectedAppliance{}, total, nil
	}

	// The VM labels and groups are decoration of a detection, so they are read
	// once for the whole page instead of per VM.
	// FIX: ListLabels should accept a filter.
	// Potentially this could be a large set.
	labels, err := s.store.VM().ListLabels(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("listing VM labels: %w", err)
	}

	groupNames := make(map[uuid.UUID]string)
	detected := make([]models.DetectedAppliance, 0, len(appliances))

	for _, appliance := range appliances {
		detectedVMs := make([]models.DetectedApplianceVM, 0, len(appliance.VMs))

		for _, vm := range appliance.VMs {
			vmLabels := labels[vm.VMID]
			if vmLabels == nil {
				vmLabels = []string{}
			}

			// FIX: this call should be on group srv as per design.
			// Services dont call other service's store directly.
			// Refactor this: 2 queries to get the group's name.
			groupIDs, err := s.store.Group().GetGroupsContainingVM(ctx, vm.VMID)
			if err != nil {
				return nil, 0, fmt.Errorf("listing groups of VM %s: %w", vm.VMID, err)
			}

			groups := make([]models.GroupIdentity, 0, len(groupIDs))
			for _, groupID := range groupIDs {
				name, seen := groupNames[groupID]
				if !seen {
					group, err := s.store.Group().Get(ctx, groupID)
					if err != nil {
						return nil, 0, fmt.Errorf("getting group %s: %w", groupID, err)
					}

					name = group.Name
					groupNames[groupID] = name
				}

				groups = append(groups, models.GroupIdentity{ID: groupID, Name: name})
			}

			detectedVMs = append(detectedVMs, models.DetectedApplianceVM{
				ID:         vm.VMID,
				Name:       vm.VMName,
				Confidence: vm.Confidence,
				Labels:     vmLabels,
				Groups:     groups,
				MatchingRules: []models.ApplianceMatchingRule{
					{RuleID: appliance.RuleID, Name: appliance.Name},
				},
			})
		}

		detected = append(detected, models.DetectedAppliance{
			RuleID:          appliance.RuleID,
			Name:            appliance.Name,
			Vendor:          appliance.Vendor,
			Category:        appliance.Category,
			OsvVerdict:      appliance.OsvVerdict,
			Confidence:      appliance.Confidence,
			VirtualMachines: detectedVMs,
		})
	}

	return detected, total, nil
}

func (s *ApplianceService) Detect(ctx context.Context, vmFilter, ruleFilter string) ([]models.DetectionResult, error) {
	virtualMachines, err := NewVMService(s.store, NewInventoryService(s.store)).ListForApplianceDetection(ctx, vmFilter)
	if err != nil {
		return []models.DetectionResult{}, fmt.Errorf("listing VMs for estimation: %w", err)
	}

	if len(virtualMachines) == 0 {
		return []models.DetectionResult{}, nil
	}

	rules, err := s.rulesService.List(ctx, ruleFilter)
	if err != nil {
		return []models.DetectionResult{}, err
	}

	if len(rules) == 0 {
		return []models.DetectionResult{}, errors.NewNoRulesError()
	}

	results := make([]models.DetectionResult, 0, len(virtualMachines)*len(rules))
	for _, vm := range virtualMachines {
		for _, rule := range rules {
			if !rule.Active {
				results = append(results, models.DetectionResult{
					VirtualMachineID:   vm.ID,
					VirtualMachineName: vm.Name,
					RuleID:             rule.ID,
					RuleName:           rule.Name,
					RuleVendor:         rule.Vendor,
					RuleCategory:       rule.Category,
					RuleKind:           rule.RuleKind,
					RuleMinMatches:     rule.MinMatches,
					RuleOsvVerdict:     rule.OsvVerdict,
					RuleConfidence:     rule.Confidence,
					Confidence:         models.NoConfidence,
					Status:             models.SkippedStatus,
				})
				continue
			}

			result, err := evaluate(vm, rule)
			if err != nil {
				return []models.DetectionResult{}, err
			}

			results = append(results, result)
		}

		select {
		case <-ctx.Done():
			return []models.DetectionResult{}, ctx.Err()
		default:
		}
	}

	return results, nil
}

// SaveDetectionResults appends results in chunks to a fresh collection.
func (s *ApplianceService) SaveDetectionResults(ctx context.Context, database *store.Database, results []models.DetectionResult) error {
	if len(results) == 0 {
		return nil
	}

	applianceRuleResultsTable := "appliance_rule_results"
	applianceConditionResultsTable := "appliance_condition_results"

	rulesAppender, conn, err := database.NewAppender(ctx, applianceRuleResultsTable)
	if err != nil {
		return err
	}
	defer func() {
		_ = rulesAppender.CloseWithCancel(ctx)
		_ = conn.Close()
	}()

	conditionsAppender, condConn, err := database.NewAppender(ctx, applianceConditionResultsTable)
	if err != nil {
		return err
	}
	defer func() {
		_ = conditionsAppender.CloseWithCancel(ctx)
		_ = condConn.Close()
	}()

	// We could increase the chunk size but the idea is to  test the context for cancelation
	// not to hang the collector when it is canceled
	const applianceResultChunkSize = 20_000
	for chunk := range slices.Chunk(results, applianceResultChunkSize) {
		err := s.store.ApplianceResults().InsertResultsWithAppender(rulesAppender, conditionsAppender, chunk)
		if err != nil {
			return err
		}

		err = stderrors.Join(rulesAppender.FlushWithCancel(ctx), conditionsAppender.FlushWithCancel(ctx))
		if err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}

	return nil
}

// NextRuleToDetect pops the next rule waiting for detection. The second return
// value is false when the queue is empty.
func (s *ApplianceService) NextRuleToDetect(ctx context.Context) (int64, bool, error) {
	return s.store.ApplianceRulesDetect().Pop(ctx)
}

// AddRuleToDetect adds a rule to the detection queue.
func (s *ApplianceService) AddRuleToDetect(ctx context.Context, ruleID int64) error {
	return s.store.ApplianceRulesDetect().Push(ctx, ruleID)
}

// DeleteRuleResults removes the rule's results from this collection.
func (s *ApplianceService) DeleteRuleResults(ctx context.Context, ruleID int64) error {
	return s.store.WithTx(ctx, func(txCtx context.Context) error {
		return s.store.ApplianceResults().DeleteResults(txCtx, ruleID)
	})
}

// ListRuleEvaluations returns one page of the rule verdict counts of the VMs in
// the collection, ordered by the requested fields.
func (s *ApplianceService) ListRuleEvaluations(ctx context.Context, params RuleEvaluationListParams) (models.RuleEvaluationPage, error) {
	if params.Expression == "" {
		return listRuleEvaluations(ctx, s.store, nil, params)
	}

	expression, err := filter.ParseWithRuleEvaluationMap([]byte(params.Expression))
	if err != nil {
		return models.RuleEvaluationPage{}, errors.NewInvalidFilterError(params.Expression, err.Error())
	}

	return listRuleEvaluations(ctx, s.store, expression, params)
}

// GetVMRuleEvaluation returns the verdict of every rule for one VM, with the
// evidence behind each verdict.
func (s *ApplianceService) GetVMRuleEvaluation(ctx context.Context, vmID string) (models.VMRuleEvaluation, error) {
	vm, err := s.store.VM().Get(ctx, vmID)
	if err != nil {
		return models.VMRuleEvaluation{}, err
	}

	summaries, err := s.store.ApplianceResults().ListRuleEvaluationSummaries(ctx, sq.Eq{"s.vm_id": vmID})
	if err != nil {
		return models.VMRuleEvaluation{}, err
	}

	rules, err := s.store.ApplianceResults().ListResults(ctx, sq.Eq{"r.vm_id": vmID})
	if err != nil {
		return models.VMRuleEvaluation{}, err
	}

	evaluation := models.VMRuleEvaluation{
		VirtualMachineID:   vm.ID,
		VirtualMachineName: vm.Name,
		Summary: models.RuleEvaluationSummary{
			VirtualMachineID:   vm.ID,
			VirtualMachineName: vm.Name,
		},
		Rules: rules,
	}

	// A VM without results still has a summary, with every count at zero.
	if len(summaries) > 0 {
		evaluation.Summary = summaries[0]
	}

	return evaluation, nil
}

// listRuleEvaluations reads one page of summaries and wraps it in the page
// envelope, so the collection-wide and the group-scoped reads share the logic.
func listRuleEvaluations(ctx context.Context, st *store.Store, filter sq.Sqlizer, params RuleEvaluationListParams) (models.RuleEvaluationPage, error) {
	sorts := make([]store.SortParam, 0, len(params.Sort))
	for _, sort := range params.Sort {
		sorts = append(sorts, store.SortParam{Field: sort.Field, Desc: sort.Desc})
	}

	opts := []store.ListOption{store.WithRuleEvaluationSort(sorts)}
	if params.Limit > 0 {
		opts = append(opts, store.WithLimit(params.Limit))
	}
	if params.Offset > 0 {
		opts = append(opts, store.WithOffset(params.Offset))
	}

	summaries, err := st.ApplianceResults().ListRuleEvaluationSummaries(ctx, filter, opts...)
	if err != nil {
		return models.RuleEvaluationPage{}, err
	}

	total, err := st.ApplianceResults().CountRuleEvaluationSummaries(ctx, filter)
	if err != nil {
		return models.RuleEvaluationPage{}, err
	}

	page := 1
	pageCount := 1
	if params.Limit > 0 {
		page = int(params.Offset/params.Limit) + 1
		pageCount = (total + int(params.Limit) - 1) / int(params.Limit)
	}

	if pageCount == 0 {
		pageCount = 1
	}

	return models.RuleEvaluationPage{
		VirtualMachines: summaries,
		Total:           total,
		Page:            page,
		PageCount:       pageCount,
	}, nil
}

// evaluate runs every condition of rule against virtualMachine and turns the
// matched conditions into a verdict and a confidence level. A rule is a match
// once it collects at least MinMatches matched conditions, and the weakest tier
// among them decides the confidence the input is worth.
func evaluate(virtualMachine models.ApplianceVirtualMachine, rule models.Rule) (models.DetectionResult, error) {
	results, detectionErr := evaluateConditions(virtualMachine, rule)
	if detectionErr != nil {
		return models.DetectionResult{}, detectionErr
	}

	detectionResult := models.DetectionResult{
		VirtualMachineID:   virtualMachine.ID,
		VirtualMachineName: virtualMachine.Name,
		RuleID:             rule.ID,
		RuleName:           rule.Name,
		RuleVendor:         rule.Vendor,
		RuleCategory:       rule.Category,
		RuleKind:           rule.RuleKind,
		RuleMinMatches:     rule.MinMatches,
		RuleOsvVerdict:     rule.OsvVerdict,
		RuleConfidence:     rule.Confidence,
		Confidence:         models.NoConfidence,
		Conditions:         results,
	}

	matchedConditions := 0
	dataUnavailable := false
	tiers := make([]int, 0, len(results))

	for _, r := range results {
		if r.Status == models.DataUnavailableStatus {
			dataUnavailable = true
			continue
		}

		if r.Status != models.MatchedStatus {
			continue
		}

		matchedConditions++
		tiers = append(tiers, r.Tier)
	}

	if matchedConditions >= rule.MinMatches && len(tiers) > 0 {
		slices.Sort(tiers)

		switch tiers[0] {
		case 1, 2:
			detectionResult.Confidence = models.ConfidenceHighLevel
		case 3, 4:
			detectionResult.Confidence = models.ConfidenceMediumLevel
		case 5:
			detectionResult.Confidence = models.ConfidenceLowerLevel
		default:
			detectionResult.Confidence = models.NoConfidence
		}

		// per design rule's value is acting as a cap
		if rule.Confidence < detectionResult.Confidence {
			detectionResult.Confidence = rule.Confidence
		}
	}

	// The verdict follows the confidence: a rule whose matched conditions do not
	// reach the weakest level is not reported as an appliance, even though its
	// conditions matched. A rule that did not match because the VM lacks the data
	// it matches on says so, so the missing data can be told apart from a miss.
	detectionResult.Status = models.NoMatchStatus
	switch {
	case detectionResult.Confidence != models.NoConfidence:
		detectionResult.Status = models.MatchedStatus
	case dataUnavailable:
		detectionResult.Status = models.DataUnavailableStatus
	}

	return detectionResult, nil
}

// evaluateConditions tries to evaluate each rule's condition against a virtual machine.
// It does not compute confidence.
func evaluateConditions(vm models.ApplianceVirtualMachine, rule models.Rule) ([]models.ConditionResult, error) {
	results := make([]models.ConditionResult, 0, len(rule.Conditions))

	for _, condition := range rule.Conditions {
		switch c := condition.(type) {
		case models.ExpressionCondition:
			expr, err := pkgfilter.ParseExpression([]byte(c.Expression))
			if err != nil {
				return []models.ConditionResult{}, errors.NewDetectionError(rule.Name, vm.ID, "expression", c.Name, "", fmt.Sprintf("invalid expression %q: %v", c.Expression, err))
			}

			fieldVals := models.VMEvaluatedAttributes{}
			diagFn := func(name string, val any) {
				fieldVals[name] = val
			}
			ok, err := pkgfilter.Evaluate(expr, vm, diagFn)
			if err != nil {
				return []models.ConditionResult{}, errors.NewDetectionError(rule.Name, vm.ID, "expression", c.Name, "", err.Error())
			}

			result := models.ConditionResult{
				Name:        c.Name,
				Status:      models.NoMatchStatus,
				Description: c.Expression,
				Tier:        c.Tier,
				VMValue:     fieldVals,
			}

			if ok {
				result.Status = models.MatchedStatus
			}

			results = append(results, result)

		case models.FuncCondition[models.DiskGeometry]:
			status, data, err := c.Func(c.Data, vm)
			if err != nil {
				return []models.ConditionResult{}, errors.NewDetectionError(rule.Name, vm.ID, "disk_geometry", c.Name, "", err.Error())
			}

			result := models.ConditionResult{
				Name:        c.Name,
				Description: c.FuncName,
				Tier:        c.Tier,
				Status:      status,
				VMValue:     data,
			}

			results = append(results, result)

		default:
			return []models.ConditionResult{}, errors.NewDetectionError(rule.Name, vm.ID, fmt.Sprintf("%T", condition), "", "", "unsupported condition type")
		}
	}

	return results, nil
}

// matchDiskGeometry counts how many of the configured disk sizes the VM carries
// within the tolerance, comparing sorted sizes. Exact mode also requires the
// same number of disks; superset mode ignores the disks the rule does not
// mention. The attributes it reports are the disk sizes the VM actually carries.
func matchDiskGeometry(diskGeometry models.DiskGeometry, vm models.ApplianceVirtualMachine) (models.StatusType, models.VMEvaluatedAttributes, error) {
	if len(vm.Disks) == 0 {
		return models.DataUnavailableStatus, models.VMEvaluatedAttributes{"disk": "[]"}, nil
	}

	disks := make([]int64, 0, len(vm.Disks))
	for _, disk := range vm.Disks {
		disks = append(disks, disk.Size)
	}

	slices.Sort(disks)

	tolerance := int64(diskGeometry.Tolerance)
	attributes := models.VMEvaluatedAttributes{"disks": slices.Clone(disks)}
	disksCount := len(disks)

	matched := 0

	for _, size := range diskGeometry.Disks {
		index := slices.IndexFunc(disks, func(disk int64) bool {
			return size-tolerance <= disk && disk <= size+tolerance
		})
		if index < 0 {
			continue
		}

		matched++
		disks = slices.Delete(disks, index, index+1) // one disk matches only once
	}

	if matched < len(diskGeometry.Disks) {
		return models.NoMatchStatus, attributes, nil
	}

	if diskGeometry.Mode == models.DiskGeometryExact && disksCount != len(diskGeometry.Disks) {
		return models.NoMatchStatus, attributes, nil
	}

	return models.MatchedStatus, attributes, nil
}
