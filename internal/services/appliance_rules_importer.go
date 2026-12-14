package services

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
)

// ApplianceRulesImportReport summarizes an appliance rules import.
type ApplianceRulesImportReport struct {
	Imported int
	Total    int
	Skipped  int
	Errors   []ApplianceRuleImportError
}

// ApplianceRuleImportError describes a rule that was not imported.
type ApplianceRuleImportError struct {
	Name string
	Err  error
}

// ruleDefinition is the on-disk shape of a rule. It mirrors the API request
// body, but it is owned by the service so importing rules does not depend on
// the HTTP layer.
type ruleDefinition struct {
	Name       string                    `json:"name"`
	Vendor     string                    `json:"vendor"`
	Category   string                    `json:"category"`
	OsvVerdict string                    `json:"osvVerdict"`
	Confidence string                    `json:"confidence"`
	MinMatched int                       `json:"minMatched"`
	Conditions []ruleConditionDefinition `json:"conditions"`
}

type ruleConditionDefinition struct {
	Name       string                  `json:"name"`
	Expression string                  `json:"expression"`
	Function   *ruleFunctionDefinition `json:"function"`
}

type ruleFunctionDefinition struct {
	Name         string                  `json:"name"`
	DiskGeometry *diskGeometryDefinition `json:"diskGeometry"`
}

type diskGeometryDefinition struct {
	Disks        []int64 `json:"disks"`
	Mode         string  `json:"mode"`
	ToleranceMib int     `json:"toleranceMib"`
}

// RuleImporter imports rules from json (currently json is the only source).
// RuleImporter **does not** validate the imported rules.
// RuleImporter should not be used outside ApplianceService. It is only exported to be tested.
type RuleImporter struct{}

// Read decodes a JSON list of rule definitions. Every definition is decoded on
// its own, so a definition with an unexpected shape is reported and skipped
// instead of failing the whole document.
func (ri *RuleImporter) Read(ctx context.Context, r io.Reader) ([]models.Rule, ApplianceRulesImportReport, error) {
	decoder := jsontext.NewDecoder(r)

	var rawMessages []jsontext.Value
	if err := json.UnmarshalDecode(decoder, &rawMessages); err != nil {
		return []models.Rule{}, ApplianceRulesImportReport{}, fmt.Errorf("decoding appliance rules: %w", err)
	}

	// The document must hold exactly one list. ReadToken reaches io.EOF only when
	// nothing follows the list, so a second list or any trailing data is an error.
	if _, err := decoder.ReadToken(); !errors.Is(err, io.EOF) {
		return []models.Rule{}, ApplianceRulesImportReport{}, fmt.Errorf("decoding appliance rules: unexpected data after the rule list")
	}

	importedRules := make([]models.Rule, 0)
	report := ApplianceRulesImportReport{}

	for i, rawMessage := range rawMessages {
		report.Total++

		var definition ruleDefinition
		if err := json.Unmarshal(rawMessage, &definition, json.MatchCaseInsensitiveNames(true)); err != nil {
			report.Skipped++
			report.Errors = append(report.Errors, ApplianceRuleImportError{
				Name: rawRuleName(rawMessage, i),
				Err:  fmt.Errorf("decoding rule: %w", err),
			})
			continue
		}

		rule, err := ri.parseDefinition(definition)
		if err != nil {
			report.Skipped++
			report.Errors = append(report.Errors, ApplianceRuleImportError{Name: definition.Name, Err: err})
			continue
		}

		importedRules = append(importedRules, rule)
	}

	return importedRules, report, nil
}

func (ri *RuleImporter) parseDefinition(rd ruleDefinition) (models.Rule, error) {
	rule := models.Rule{
		Active:     true,
		Conditions: make([]any, 0),
	}

	rule.Name = strings.TrimSpace(rd.Name)
	if rule.Name == "" {
		return models.Rule{}, fmt.Errorf("name is required")
	}

	rule.Vendor = strings.TrimSpace(rd.Vendor)
	if rule.Vendor == "" {
		return models.Rule{}, fmt.Errorf("vendor is required")
	}

	rule.Category = strings.TrimSpace(rd.Category)
	if rule.Category == "" {
		return models.Rule{}, fmt.Errorf("category is required")
	}

	switch strings.ToLower(strings.TrimSpace(rd.OsvVerdict)) {
	case "blocked":
		rule.OsvVerdict = models.OsvBlocked
	case "conditional":
		rule.OsvVerdict = models.OsvConditional
	case "supported":
		rule.OsvVerdict = models.OsvSupported
	case "unknown":
		rule.OsvVerdict = models.OsvUnknown
	default:
		return models.Rule{}, fmt.Errorf("unknown osvVerdict %q", rd.OsvVerdict)
	}

	switch strings.ToLower(strings.TrimSpace(rd.Confidence)) {
	case "high":
		rule.Confidence = models.ConfidenceHighLevel
	case "medium":
		rule.Confidence = models.ConfidenceMediumLevel
	case "low":
		rule.Confidence = models.ConfidenceLowerLevel
	default:
		return models.Rule{}, fmt.Errorf("unknown confidence %q", rd.Confidence)
	}

	rule.MinMatches = rd.MinMatched

	if len(rd.Conditions) == 0 {
		return models.Rule{}, fmt.Errorf("rule %s has no conditions", rd.Name)
	}

	for i, condition := range rd.Conditions {
		input, err := ri.parseCondition(condition)
		if err != nil {
			return models.Rule{}, fmt.Errorf("condition[%d]: %w", i, err)
		}
		rule.Conditions = append(rule.Conditions, input)
	}

	return rule, nil
}

func (ri *RuleImporter) parseCondition(rc ruleConditionDefinition) (models.ConditionInput, error) {
	name := strings.TrimSpace(rc.Name)
	if name == "" {
		return models.ConditionInput{}, fmt.Errorf("name is required")
	}

	switch {
	case rc.Expression != "" && rc.Function != nil:
		return models.ConditionInput{}, fmt.Errorf("condition %q sets both expression and function", name)

	case rc.Expression != "":
		return models.ConditionInput{Name: name, Expression: rc.Expression}, nil

	case rc.Function != nil:
		function, err := ri.parseFunctionDefinition(*rc.Function)
		if err != nil {
			return models.ConditionInput{}, fmt.Errorf("condition %q: %w", name, err)
		}

		return models.ConditionInput{Name: name, Function: &function}, nil

	default:
		return models.ConditionInput{}, fmt.Errorf("condition %q must set either expression or function", name)
	}
}

func (ri *RuleImporter) parseFunctionDefinition(fd ruleFunctionDefinition) (models.FunctionInput, error) {
	name := strings.TrimSpace(fd.Name)
	if name != diskGeometryCondition {
		return models.FunctionInput{}, fmt.Errorf("unknown function %q", fd.Name)
	}

	if fd.DiskGeometry == nil {
		return models.FunctionInput{}, fmt.Errorf("function %q requires a diskGeometry payload", name)
	}

	geometry := fd.DiskGeometry
	mode := models.DiskGeometryMode(strings.TrimSpace(geometry.Mode))
	if mode != models.DiskGeometryExact && mode != models.DiskGeometrySuperset {
		return models.FunctionInput{}, fmt.Errorf("unknown disk geometry mode %q", geometry.Mode)
	}

	if len(geometry.Disks) == 0 {
		return models.FunctionInput{}, fmt.Errorf("disk geometry requires at least one disk")
	}

	for _, disk := range geometry.Disks {
		if disk < 1 {
			return models.FunctionInput{}, fmt.Errorf("disk size %d must be positive", disk)
		}
	}

	if geometry.ToleranceMib < 0 {
		return models.FunctionInput{}, fmt.Errorf("toleranceMib %d must not be negative", geometry.ToleranceMib)
	}

	return models.FunctionInput{
		Name: name,
		DiskGeometry: &models.DiskGeometry{
			Disks:     geometry.Disks,
			Tolerance: geometry.ToleranceMib,
			Mode:      mode,
		},
	}, nil
}

// rawRuleName reads the name of a definition that could not be decoded. The
// shape is wrong, but the name is usually still readable and it is what the
// report and the logs key on, so the position is only a fallback.
func rawRuleName(rawMessage jsontext.Value, position int) string {
	var probe struct {
		Name string `json:"name"`
	}

	probeErr := json.Unmarshal(rawMessage, &probe, json.MatchCaseInsensitiveNames(true))
	if probeErr == nil {
		name := strings.TrimSpace(probe.Name)
		if name != "" {
			return name
		}
	}

	return fmt.Sprintf("rule[%d]", position)
}
