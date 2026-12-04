package models

// ConfidenceLevel is the strength of a detection, both of a single condition and
// of the rule verdict built from it.
type ConfidenceLevel int

const (
	NoConfidence ConfidenceLevel = iota
	ConfidenceLowerLevel
	ConfidenceMediumLevel
	ConfidenceHighLevel
)

// OsvVerdict is what OSV states about migrating an appliance.
type OsvVerdict int

const (
	OsvBlocked OsvVerdict = iota
	OsvConditional
	OsvSupported
	OsvUnknown
)

// MigrationReadiness is what an OSV verdict means for migrating the appliance.
// The values run from the best readiness to the worst, with the unknown verdict
// last, so a list can be ordered by this field directly.
type MigrationReadiness int

const (
	ReadinessSupported MigrationReadiness = iota
	ReadinessPreparationNeeded
	ReadinessNotSupported
	ReadinessUnknown
)

// MigrationReadiness maps the verdict of a rule to the readiness it implies for
// the appliance it detected.
func (v OsvVerdict) MigrationReadiness() MigrationReadiness {
	switch v {
	case OsvSupported:
		return ReadinessSupported
	case OsvConditional:
		return ReadinessPreparationNeeded
	case OsvBlocked:
		return ReadinessNotSupported
	default:
		return ReadinessUnknown
	}
}

// RuleKind tells the built-in rules from the ones users create.
type RuleKind int

const (
	DefaultRule RuleKind = iota
	CustomRule
)

// StatusType is the verdict of a rule or of one of its conditions.
type StatusType uint8

const (
	NotEvaluatedStatus StatusType = iota
	MatchedStatus
	NoMatchStatus
	DataUnavailableStatus
	// SkippedStatus is a rule verdict only: the rule is disabled or was not part
	// of the snapshot, so no condition was evaluated for it.
	SkippedStatus
)

// Rule is an appliance detection rule with its executable conditions.
type Rule struct {
	ID         int64
	Name       string
	Vendor     string
	Active     bool
	RuleKind   RuleKind
	Category   string
	OsvVerdict OsvVerdict
	Confidence ConfidenceLevel
	MinMatches int

	Conditions []any
}

// DetectionResult is the outcome of evaluating one rule against one virtual
// machine.
type DetectionResult struct {
	VirtualMachineID   string
	VirtualMachineName string
	RuleID             int64
	RuleName           string
	RuleVendor         string
	RuleCategory       string
	RuleKind           RuleKind
	// RuleMinMatches is the number of conditions the rule required and
	// RuleConfidence caps the confidence the matched conditions earned.
	RuleMinMatches int
	RuleOsvVerdict OsvVerdict
	RuleConfidence ConfidenceLevel
	Confidence     ConfidenceLevel
	Status         StatusType
	Conditions     []ConditionResult
}

type VMEvaluatedAttributes map[string]any

// ConditionResult is the outcome of one rule condition. Detection returns the
// full condition list instead of only the matched ones, so a result explains
// both why a rule matched and why it did not, and the store keeps that evidence
// next to the verdict.
type ConditionResult struct {
	// Name identifies
	Name string
	// Description is the expression or the function that was evaluated
	Description string
	// Tier is the strength of a match, 1-2 high, 3-4 medium, 5-6 low. It drives
	// the confidence the rule produces and is not stored, since it follows from
	// the condition name.
	Tier int
	// Status is the condition verdict; only matched conditions count towards the
	// rule's minimum matches.
	Status StatusType
	// VMValue is the VM attribute and value the condition looked at.
	VMValue VMEvaluatedAttributes
}

// ExpressionCondition is a filter expression evaluated against
// ApplianceVirtualMachine. It is the only non-func condition shape.
type ExpressionCondition struct {
	Name       string
	Tier       int
	Expression string
}

// FuncCondition pairs a condition with the predicate that evaluates it. The
// registry resolves the function name once, at rule creation, so detection only
// calls Func and never looks the name up per VM.
type FuncCondition[T any] struct {
	Data     T
	Name     string
	Tier     int
	FuncName string
	Func     func(value T, vm ApplianceVirtualMachine) (StatusType, VMEvaluatedAttributes, error)
}

// ConditionFuncs maps a persisted function name to its implementation. An
// implementation is either func(T, ApplianceVirtualMachine) (StatusType,
// VMEvaluatedAttributes, error) or func([]T, ApplianceVirtualMachine)
// (StatusType, VMEvaluatedAttributes, error), depending on how many values the
// condition carries. The tuple makes a condition explain itself: the status is
// the verdict, and the attributes are the VM values it was based on.
type ConditionFuncs map[string]any

// ConditionInput is a condition as the client described it. It is not
// executable: the payload is keyed by a function name the service has to
// resolve against its registry, and the tier is assigned by the service.
// Services resolve every ConditionInput before handing a Rule to the store;
// rules seeded internally may carry executable conditions directly.
type ConditionInput struct {
	Name       string
	Expression string
	Function   *FunctionInput
}

// FunctionInput names a registered predicate and carries the payload the name
// resolves to. Exactly one payload field is set.
type FunctionInput struct {
	Name         string
	DiskGeometry *DiskGeometry
}

type DiskGeometry struct {
	Disks     []int64
	Tolerance int
	Mode      DiskGeometryMode
}

type DiskGeometryMode string

const (
	DiskGeometryExact    DiskGeometryMode = "exact"
	DiskGeometrySuperset DiskGeometryMode = "superset"
)

// RuleEvaluationSummary is how one virtual machine stands against the rules in a
// snapshot. The four verdict counts are disjoint and add up to TotalRuleCount.
type RuleEvaluationSummary struct {
	VirtualMachineID     string
	VirtualMachineName   string
	TotalRuleCount       int
	MatchingRuleCount    int
	UnmatchedRuleCount   int
	MissingDataRuleCount int
	SkippedRuleCount     int
}

// RuleEvaluationPage is one page of the rule verdict counts of a collection.
type RuleEvaluationPage struct {
	VirtualMachines []RuleEvaluationSummary
	Total           int
	Page            int
	PageCount       int
}

// VMRuleEvaluation is every rule verdict of one virtual machine, with the
// evidence behind each verdict.
type VMRuleEvaluation struct {
	VirtualMachineID   string
	VirtualMachineName string
	Summary            RuleEvaluationSummary
	Rules              []DetectionResult
}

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
