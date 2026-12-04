package services

import (
	"context"
	"fmt"
	"slices"

	sq "github.com/Masterminds/squirrel"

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

func NewApplianceService(st *store.Store, rulesService *ApplianceRulesService) (*ApplianceService, error) {
	return &ApplianceService{
		store:        st,
		rulesService: rulesService,
	}, nil
}

// List returns appliances detected from vApp product metadata, optionally
// narrowed by a filter expression.
func (s *ApplianceService) List(ctx context.Context, byExpression string) ([]models.Appliance, error) {
	var expression sq.Sqlizer
	if byExpression != "" {
		parsed, err := filter.ParseWithApplianceMap([]byte(byExpression))
		if err != nil {
			return nil, errors.NewInvalidFilterError(byExpression, err.Error())
		}
		expression = parsed
	}

	return s.store.Appliance().List(ctx, expression)
}

func (s *ApplianceService) Save(ctx context.Context, results []models.DetectionResult) error {
	return s.store.Appliance().InsertResults(ctx, results)
}

func (s *ApplianceService) Detect(ctx context.Context, vmFilter, ruleFilter string) ([]models.DetectionResult, error) {
	virtualMachines, err := NewVMService(s.store).ListForApplianceDetection(ctx, vmFilter)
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
				continue
			}

			result, err := evaluate(vm, rule)
			if err != nil {
				return []models.DetectionResult{}, err
			}

			results = append(results, result)
		}
	}

	return results, nil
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
		RuleConfidence:     rule.Confidence,
		RuleOsvVerdict:     rule.OsvVerdict,
		Confidence:         models.NoConfidence,
		Conditions:         results,
	}

	matchedConditions := 0
	tiers := make([]int, 0, len(results))

	for _, r := range results {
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
	// conditions matched.
	detectionResult.Status = models.NoMatchStatus
	if detectionResult.Confidence != models.NoConfidence {
		detectionResult.Status = models.MatchedStatus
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
