package models

// DetectedAppliance is an appliance at least one rule matched, with the virtual
// machines running it.
type DetectedAppliance struct {
	RuleID          int64
	Name            string
	Vendor          string
	Category        string
	OsvVerdict      OsvVerdict
	Confidence      ConfidenceLevel
	VirtualMachines []DetectedApplianceVM
}

// DetectedApplianceVM is a virtual machine running a detected appliance.
type DetectedApplianceVM struct {
	ID            string
	Name          string
	Confidence    ConfidenceLevel
	Labels        []string
	Groups        []GroupIdentity
	MatchingRules []ApplianceMatchingRule
}

// ApplianceMatchingRule is a rule that detected an appliance on a virtual
// machine.
type ApplianceMatchingRule struct {
	RuleID int64
	Name   string
}

// ApplianceVirtualMachine carries the VM attributes appliance rules are
// evaluated against. It holds only the fields rules can match on, so detection
// does not depend on the full VM model.
type ApplianceVirtualMachine struct {
	ID              string
	Name            string `expression_field:"name"`
	ProductName     string `expression_field:"vapp_product"`
	Annotation      string `expression_field:"annotation"`
	GuestID         string `expression_field:"guest_id"`
	OSTools         string `expression_field:"os_tools"`
	NestedHVEnabled bool   `expression_field:"nested_hv"`
	NICCount        int32  `expression_field:"nic_count"`
	Disks           []ApplianceDisk
}

type ApplianceDisk struct {
	File string
	Size int64
}
