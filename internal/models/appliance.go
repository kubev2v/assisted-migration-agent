package models

type VirtualMachinesIdentites map[string]ApplianceVM

type ApplianceVM struct {
	Name       string
	Confidence ConfidenceLevel
}

type Appliance struct {
	Name            string
	Vendor          string
	Version         string
	Confidence      ConfidenceLevel
	FullVersion     string
	VendorUrl       string
	ProductUrl      string
	ApplicationUrl  string
	VirtualMachines VirtualMachinesIdentites
}

// ApplianceVirtualMachine carries the VM attributes appliance rules are
// evaluated against. It holds only the fields rules can match on, so detection
// does not depend on the full VM model.
type ApplianceVirtualMachine struct {
	ID              string
	Name            string
	Annotation      string
	Folder          string
	Host            string
	UUID            string
	Firmware        string
	PowerState      string
	ConnectionState string
	GuestID         string
	NestedHVEnabled bool
	CpuCount        int32
	CoresPerSocket  int32
	MemoryMB        int32
	DiskSize        int64
	NICCount        int32
	Datacenter      string
	Cluster         string
	HostName        string
	IPAddress       string
	Disks           []ApplianceDisk
}

type ApplianceDisk struct {
	File string
	Size int64
}

type ConfidenceLevel int

const (
	NoConfidence ConfidenceLevel = iota
	ConfidenceLowerLevel
	ConfidenceMediumLevel
	ConfidenceHighLevel
)

type OsvVerdict int

const (
	OsvBlocked OsvVerdict = iota
	OsvConditional
	OsvSupported
	OsvUnknown
)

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
)

// DetectionResult is the outcome of evaluating one rule against one virtual
// machine.
type DetectionResult struct {
	VirtualMachineID   string
	VirtualMachineName string
	RuleID             int64
	RuleName           string
	RuleVendor         string
	RuleCategory       string
	RuleOsvVerdict     OsvVerdict
	RuleConfidence     ConfidenceLevel
	Confidence         ConfidenceLevel
	Status             StatusType
	Conditions         []ConditionResult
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

// DetectionError reports a rule that could not be evaluated at all, for example
// an expression that no longer parses. Detection fails the whole run instead of
// reporting a result, because an unevaluated rule cannot be told apart from a
// rule that did not match.
type DetectionError struct {
	VirtualMachineID string
	RuleName         string
	Err              error
}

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

// ConditionFuncs maps a persisted function name to its implementation. An
// implementation is either func(T, ApplianceVirtualMachine) (StatusType,
// VMEvaluatedAttributes, error) or func([]T, ApplianceVirtualMachine)
// (StatusType, VMEvaluatedAttributes, error), depending on how many values the
// condition carries. The tuple makes a condition explain itself: the status is
// the verdict, and the attributes are the VM values it was based on.
type ConditionFuncs map[string]any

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
