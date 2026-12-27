package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	sq "github.com/Masterminds/squirrel"

	"github.com/kubev2v/assisted-migration-agent/internal/filter"
	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/store"
	svcErrors "github.com/kubev2v/assisted-migration-agent/pkg/errors"
	pkgfilter "github.com/kubev2v/assisted-migration-agent/pkg/filter"
)

const (
	diskGeometryCondition = "disk_geometry"
)

// ruleConditionTiers is the closed vocabulary of condition names a rule may
// use. The tier tells how strongly a matched condition implies the appliance:
// 1-2 high, 3-4 medium, 5 low. A condition name missing here is rejected,
// because the tier drives the confidence the rule can produce.
var ruleConditionTiers = map[string]int{
	"vapp_product":  1,
	"annotation":    2,
	"guest_id":      3,
	"os_tools":      3,
	"mount_preffix": 4,
	"nic_count":     5,
	"disk_geometry": 5,
	"nested_hv":     5,
	"name":          6,
}

type ApplianceRulesService struct {
	store          *store.Store
	conditionFuncs models.ConditionFuncs
}

func NewApplianceRulesService(st *store.Store) (*ApplianceRulesService, error) {
	return &ApplianceRulesService{
		store: st,
		conditionFuncs: models.ConditionFuncs{
			"disk_geometry_exact":    matchDiskGeometry,
			"disk_geometry_superset": matchDiskGeometry,
		},
	}, nil
}

func (s *ApplianceRulesService) List(ctx context.Context, ruleFilter string) ([]models.Rule, error) {
	var expression sq.Sqlizer
	if ruleFilter != "" {
		parsed, err := filter.ParseWithRuleMap([]byte(ruleFilter))
		if err != nil {
			return nil, svcErrors.NewInvalidFilterError(ruleFilter, err.Error())
		}
		expression = parsed
	}

	return s.store.ApplianceRules().ListRules(ctx, s.conditionFuncs, expression)
}

func (s *ApplianceRulesService) Get(ctx context.Context, ruleId int64) (models.Rule, error) {
	return s.store.ApplianceRules().GetRule(ctx, s.conditionFuncs, ruleId)
}

func (s *ApplianceRulesService) Create(ctx context.Context, rule models.Rule) (models.Rule, error) {
	resolved, err := s.resolveRule(rule)
	if err != nil {
		return models.Rule{}, err
	}

	// The kind is server owned: anything a client sends is dropped.
	resolved.RuleKind = models.CustomRule

	var created models.Rule
	err = s.store.WithTx(ctx, func(txCtx context.Context) error {
		stored, err := s.store.ApplianceRules().CreateRule(txCtx, resolved)
		if err != nil {
			return err
		}

		created, err = s.store.ApplianceRules().GetRule(txCtx, s.conditionFuncs, stored.ID)
		return err
	})
	if err != nil {
		return models.Rule{}, err
	}

	return created, nil
}

// UpdateRule replaces a rule and its conditions, or creates the rule when its
// id does not exist. The second return value reports which of the two happened.
// The kind of an existing rule is never changed; a new rule keeps the kind the
// caller supplied.
func (s *ApplianceRulesService) Update(ctx context.Context, r models.Rule) (rule models.Rule, created bool, err error) {
	resolved, err := s.resolveRule(r)
	if err != nil {
		return models.Rule{}, false, err
	}

	err = s.store.WithTx(ctx, func(txCtx context.Context) error {
		_, err := s.store.ApplianceRules().GetRule(txCtx, s.conditionFuncs, resolved.ID)
		switch {
		case err == nil:
			if err := s.store.ApplianceRules().UpdateRule(txCtx, resolved); err != nil {
				return err
			}

			rule, err = s.store.ApplianceRules().GetRule(txCtx, s.conditionFuncs, resolved.ID)

			return err
		case svcErrors.IsResourceNotFoundError(err):
			// The id is assigned by the store, so the client id is dropped.
			resolved.ID = 0

			stored, err := s.store.ApplianceRules().CreateRule(txCtx, resolved)
			if err != nil {
				return err
			}

			created = true
			rule, err = s.store.ApplianceRules().GetRule(txCtx, s.conditionFuncs, stored.ID)

			return err
		default:
			return err
		}
	})
	if err != nil {
		return models.Rule{}, false, err
	}

	return rule, created, nil
}

// Delete removes a custom rule and its conditions. Deleting a rule that does
// not exist is not an error.
func (s *ApplianceRulesService) Delete(ctx context.Context, id int64) error {
	return s.store.WithTx(ctx, func(txCtx context.Context) error {
		rule, err := s.Get(txCtx, id)
		if err != nil {
			if svcErrors.IsResourceNotFoundError(err) {
				return nil
			}
			return err
		}

		if rule.RuleKind == models.DefaultRule {
			return svcErrors.NewInvalidRuleError("built-in rules cannot be deleted")
		}

		return s.store.ApplianceRules().DeleteRule(txCtx, id)
	})
}

// Import reads rule definitions from r and applies them to the default rules.
// Custom rules are left untouched. A rule whose name matches a custom rule, a
// duplicate rule name in the file, or an invalid definition is skipped and
// reported. A default rule with the same name is updated in place, any other
// valid rule is created, and a rule that cannot be written is reported and
// skipped.
func (s *ApplianceRulesService) Import(ctx context.Context, r io.Reader) (ApplianceRulesImportReport, error) {
	ri := &RuleImporter{}

	importedRules, report, err := ri.Read(ctx, r)
	if err != nil {
		return report, err
	}

	existing, err := s.List(ctx, "")
	if err != nil {
		return ApplianceRulesImportReport{}, fmt.Errorf("listing appliance rules: %w", err)
	}

	customNames := make(map[string]struct{}, len(existing))
	for _, rule := range existing {
		if rule.RuleKind == models.CustomRule {
			customNames[rule.Name] = struct{}{}
		}
	}

	seenNames := make(map[string]struct{}, len(importedRules))
	dedupRules := make([]models.Rule, 0, len(importedRules))

	// 1.Check for duplicates among imported rules and custom rules
	for _, ir := range importedRules {
		if _, duplicate := seenNames[ir.Name]; duplicate {
			report.Skipped++
			report.Errors = append(report.Errors, ApplianceRuleImportError{
				Name: ir.Name,
				Err:  fmt.Errorf("duplicate rule name %q in import file", ir.Name),
			})
			continue
		}

		seenNames[ir.Name] = struct{}{}

		if _, exists := customNames[ir.Name]; exists {
			report.Skipped++
			report.Errors = append(report.Errors, ApplianceRuleImportError{
				Name: ir.Name,
				Err:  fmt.Errorf("a custom rule with the same name already exists"),
			})
			continue
		}

		dedupRules = append(dedupRules, ir)
	}

	// 2.validate the remaining rules
	validatedRules := make([]models.Rule, 0, len(dedupRules))
	for _, r := range dedupRules {
		resolved, err := s.resolveRule(r)
		if err != nil {
			report.Skipped++
			report.Errors = append(report.Errors, ApplianceRuleImportError{Name: r.Name, Err: err})
			continue
		}

		resolved.RuleKind = models.DefaultRule
		validatedRules = append(validatedRules, resolved)
	}

	if len(validatedRules) == 0 {
		return report, nil
	}

	// 3. Upsert the validated rules. A default rule with the same name keeps its
	// id and has its fields and conditions replaced; a rule with a new name is
	// created. Custom rules are skipped above, so they are never touched.
	if err := s.store.WithTx(ctx, func(txCtx context.Context) error {
		defaultIDs := make(map[string]int64, len(existing))
		defaultState := make(map[string]bool, len(existing))
		for _, rule := range existing {
			if rule.RuleKind == models.DefaultRule {
				defaultIDs[rule.Name] = rule.ID
				defaultState[rule.Name] = rule.Active
			}
		}

		for _, rule := range validatedRules {
			rule.ID = defaultIDs[rule.Name]

			var err error
			if rule.ID == 0 {
				_, err = s.store.ApplianceRules().CreateRule(txCtx, rule)
			} else {
				// keep the user's value for active flag
				rule.Active = defaultState[rule.Name]
				err = s.store.ApplianceRules().UpdateRule(txCtx, rule)
			}

			if err != nil {
				report.Skipped++
				report.Errors = append(
					report.Errors,
					ApplianceRuleImportError{Name: rule.Name, Err: err},
				)
				continue
			}

			report.Imported++
		}

		// if there're no imported rules, rollback
		if report.Imported == 0 {
			return errors.New("invalid rule files. 0 files had been imported")
		}

		return nil
	}); err != nil {
		return report, err
	}

	return report, nil
}

// Activate turns a rule on or off. The rule is read first so the update keeps
// every other stored field as it is.
func (s *ApplianceRulesService) Activate(ctx context.Context, ruleID int64, active bool) error {
	return s.store.WithTx(ctx, func(txCtx context.Context) error {
		rule, err := s.store.ApplianceRules().GetRule(txCtx, s.conditionFuncs, ruleID)
		if err != nil {
			return err
		}

		rule.Active = active

		return s.store.ApplianceRules().UpdateRule(txCtx, rule)
	})
}

func (s *ApplianceRulesService) resolveRule(rule models.Rule) (models.Rule, error) {
	rule.Name = strings.TrimSpace(rule.Name)
	rule.Vendor = strings.TrimSpace(rule.Vendor)
	rule.Category = strings.TrimSpace(rule.Category)

	if rule.MinMatches < 1 {
		return models.Rule{}, svcErrors.NewInvalidRuleError("minMatched must be at least 1")
	}

	if rule.MinMatches > len(rule.Conditions) {
		return models.Rule{}, svcErrors.NewInvalidRuleError(fmt.Sprintf(
			"minMatched is %d but the rule has %d conditions", rule.MinMatches, len(rule.Conditions),
		))
	}

	conditions := make([]any, 0, len(rule.Conditions))
	seenNames := make(map[string]struct{}, len(rule.Conditions))

	// A models.ConditionInput is resolved here. Any other type already carries
	// an implementation and is used as it is, so it is not checked: internal
	// seeds are trusted and are the only source of executable conditions.
	for i, condition := range rule.Conditions {
		input, ok := condition.(models.ConditionInput)
		if !ok {
			conditions = append(conditions, condition)
			continue
		}

		if _, duplicate := seenNames[input.Name]; duplicate {
			return models.Rule{}, svcErrors.NewInvalidRuleError(fmt.Sprintf(
				"condition[%d]: duplicate condition name %q", i, input.Name,
			))
		}
		seenNames[input.Name] = struct{}{}

		resolved, err := s.resolveCondition(i, input)
		if err != nil {
			return models.Rule{}, err
		}

		conditions = append(conditions, resolved)
	}

	rule.Conditions = conditions

	return rule, nil
}

// resolveCondition turns one client condition into an executable one. The index
// is only used to point at the offending condition in errors.
func (s *ApplianceRulesService) resolveCondition(index int, input models.ConditionInput) (any, error) {
	tier, ok := ruleConditionTiers[input.Name]
	if !ok {
		known := make([]string, 0, len(ruleConditionTiers))
		for name := range ruleConditionTiers {
			known = append(known, name)
		}
		slices.Sort(known)

		return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf(
			"condition[%d]: unknown condition %q, known conditions: %s",
			index, input.Name, strings.Join(known, ", "),
		))
	}

	switch {
	case input.Expression != "" && input.Function != nil:
		return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf(
			"condition[%d]: invalid condition: both function name and expression are provided", index,
		))

	case input.Expression != "":
		expression, err := pkgfilter.ParseExpression([]byte(input.Expression))
		if err != nil {
			return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf("condition[%d]: invalid expression %q: %v", index, input.Expression, err))
		}

		// Evaluating against an empty VM catches expressions that reference
		// attributes rules cannot match on, or that compare incompatible
		// types.
		if _, err := pkgfilter.Evaluate(expression, models.ApplianceVirtualMachine{}, func(string, any) {}); err != nil {
			return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf("condition[%d]: expression %q cannot be evaluated: %v", index, input.Expression, err))
		}

		return models.ExpressionCondition{
			Name:       input.Name,
			Tier:       tier,
			Expression: input.Expression,
		}, nil

	case input.Function != nil:
		function := input.Function

		switch function.Name {
		case diskGeometryCondition:
			if function.DiskGeometry == nil {
				return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf(
					"condition[%d]: function %q requires a disk_geometry payload", index, function.Name,
				))
			}

			funcName := "disk_geometry_" + string(function.DiskGeometry.Mode)
			match, ok := s.conditionFuncs[funcName]
			if !ok {
				return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf(
					"condition[%d]: unknown disk geometry mode %q", index, function.DiskGeometry.Mode,
				))
			}

			for _, disk := range function.DiskGeometry.Disks {
				if disk < int64(function.DiskGeometry.Tolerance) {
					return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf(
						"condition[%d]: disk size %d must be greater than the tolerance %d",
						index, disk, function.DiskGeometry.Tolerance,
					))
				}
			}

			matchFunc, ok := match.(func(models.DiskGeometry, models.ApplianceVirtualMachine) (models.StatusType, models.VMEvaluatedAttributes, error))
			if !ok {
				return nil, fmt.Errorf("condition function %q has unexpected type %T", funcName, match)
			}

			return models.FuncCondition[models.DiskGeometry]{
				Data:     *function.DiskGeometry,
				Name:     input.Name,
				Tier:     tier,
				FuncName: funcName,
				Func:     matchFunc,
			}, nil
		default:
			return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf(
				"condition[%d]: unknown function %q, known functions: disk_geometry", index, function.Name,
			))
		}

	default:
		return nil, svcErrors.NewInvalidRuleError(fmt.Sprintf("condition[%d]: either expression or function must be set", index))
	}
}
