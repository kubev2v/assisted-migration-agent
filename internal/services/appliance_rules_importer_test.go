package services_test

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/internal/models"
	"github.com/kubev2v/assisted-migration-agent/internal/services"
)

// RuleImporter only parses a rule document. Rule semantics are not its concern:
// minMatched bounds, duplicate condition names, expression syntax, expression
// fields, condition vocabulary and tiers are all validated elsewhere
// so the specs below assert that such definitions are imported as written.
// A definition without conditions is rejected, because the document shape asks
// for a condition list.
var _ = Describe("RuleImporter", func() {
	Context("Given a document that is not a rule list", func() {
		When("the document is read", func() {
			// Given a payload that is not valid JSON
			// When the importer reads it
			// Then it fails and reports nothing
			It("should reject a payload that is not valid JSON", func() {
				// Act
				rules, report, err := readImporterDocument(`[{"name":`)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("decoding appliance rules"))
				Expect(rules).To(BeEmpty())
				Expect(report).To(Equal(services.ApplianceRulesImportReport{}))
			})

			// Given a payload that is a JSON object instead of a list
			// When the importer reads it
			// Then it fails and reports nothing
			It("should reject a JSON object", func() {
				// Act
				rules, report, err := readImporterDocument(`{"name": "alpha"}`)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("decoding appliance rules"))
				Expect(rules).To(BeEmpty())
				Expect(report).To(Equal(services.ApplianceRulesImportReport{}))
			})

			// Given an empty JSON document
			// When the importer reads it
			// Then it succeeds with no rules and a zero report
			It("should accept null as an empty list", func() {
				// Act
				rules, report, err := readImporterDocument(`null`)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
				Expect(report).To(Equal(services.ApplianceRulesImportReport{}))
			})

			// Given a rule list followed by another JSON value
			// When the importer reads it
			// Then it fails, because the document is not a single rule list
			DescribeTable("should reject data after the rule list",
				func(document string) {
					// Act
					rules, report, err := readImporterDocument(document)

					// Assert
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("after the rule list"))
					Expect(rules).To(BeEmpty())
					Expect(report).To(Equal(services.ApplianceRulesImportReport{}))
				},
				Entry("another list", `[{"name": "alpha"}] [{"name": "beta"}]`),
				Entry("trailing garbage", `[{"name": "alpha"}] }`),
			)
		})
	})

	Context("Given a well formed rule list", func() {
		When("the rules are read", func() {
			// Given a definition whose text fields are padded and whose condition set has two entries
			// When the definition is read
			// Then every field is mapped and the text fields are trimmed
			It("should map every rule field", func() {
				// Arrange
				definition := importerRule("  alpha  ")
				definition["vendor"] = "  VMware  "
				definition["category"] = "  Backup  "
				definition["minMatched"] = 2
				definition["conditions"] = []map[string]any{
					importerExpressionCondition("name", `Name = "vm-01"`),
					importerExpressionCondition("annotation", `Annotation = "appliance"`),
				}

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Total).To(Equal(1))
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())
				Expect(rules).To(HaveLen(1))

				Expect(rules[0].Name).To(Equal("alpha"))
				Expect(rules[0].Vendor).To(Equal("VMware"))
				Expect(rules[0].Category).To(Equal("Backup"))
				Expect(rules[0].MinMatches).To(Equal(2))
				Expect(rules[0].RuleKind).To(Equal(models.DefaultRule))
				Expect(rules[0].OsvVerdict).To(Equal(models.OsvSupported))
				Expect(rules[0].Confidence).To(Equal(models.ConfidenceHighLevel))
				Expect(rules[0].Conditions).To(Equal([]any{
					models.ConditionInput{Name: "name", Expression: `Name = "vm-01"`},
					models.ConditionInput{Name: "annotation", Expression: `Annotation = "appliance"`},
				}))
			})

			// Given an osvVerdict in the accepted vocabulary, in any case, possibly padded
			// When the definition is read
			// Then the verdict is normalised to the matching constant
			DescribeTable("should map the osvVerdict",
				func(verdict string, expected models.OsvVerdict) {
					// Arrange
					definition := importerRule("alpha")
					definition["osvVerdict"] = verdict

					// Act
					rules, _, err := readImporterRules(definition)

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(rules).To(HaveLen(1))
					Expect(rules[0].OsvVerdict).To(Equal(expected))
				},
				Entry("blocked", "blocked", models.OsvBlocked),
				Entry("conditional", "conditional", models.OsvConditional),
				Entry("supported", "supported", models.OsvSupported),
				Entry("unknown", "unknown", models.OsvUnknown),
				Entry("mixed case", "SupporteD", models.OsvSupported),
				Entry("padded", "  blocked  ", models.OsvBlocked),
			)

			// Given a confidence in the accepted vocabulary, in any case, possibly padded
			// When the definition is read
			// Then the confidence is normalised to the matching constant
			DescribeTable("should map the confidence",
				func(confidence string, expected models.ConfidenceLevel) {
					// Arrange
					definition := importerRule("alpha")
					definition["confidence"] = confidence

					// Act
					rules, _, err := readImporterRules(definition)

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(rules).To(HaveLen(1))
					Expect(rules[0].Confidence).To(Equal(expected))
				},
				Entry("high", "high", models.ConfidenceHighLevel),
				Entry("medium", "medium", models.ConfidenceMediumLevel),
				Entry("low", "low", models.ConfidenceLowerLevel),
				Entry("mixed case", "MeDiuM", models.ConfidenceMediumLevel),
				Entry("padded", "  high  ", models.ConfidenceHighLevel),
			)

			// Given three definitions of which the second one cannot be parsed
			// When the list is read
			// Then the total counts every definition, the invalid one is reported by its raw name, and the two others are returned in order
			It("should count invalid definitions in the total and keep the valid ones", func() {
				// Arrange
				invalid := importerRule("  bad  ")
				invalid["confidence"] = "impossible"

				// Act
				rules, report, err := readImporterRules(importerRule("alpha"), invalid, importerRule("beta"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Total).To(Equal(3))
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Name).To(Equal("  bad  "))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring("unknown confidence"))
				Expect(rules).To(HaveLen(2))
				Expect([]string{rules[0].Name, rules[1].Name}).To(Equal([]string{"alpha", "beta"}))
			})

			// Given one rule with three conditions followed by two more rules
			// When the list is read
			// Then the rules and the conditions keep the order of the document
			It("should keep the order of the rules and their conditions", func() {
				// Arrange
				definition := importerRulesWithConditions(
					"alpha",
					importerExpressionCondition("name", `Name = "vm-01"`),
					importerExpressionCondition("annotation", `Annotation = "appliance"`),
					importerExpressionCondition("guest_id", `GuestID = "rhel9_64Guest"`),
				)

				// Act
				rules, _, err := readImporterRules(definition, importerRule("beta"), importerRule("gamma"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(HaveLen(3))
				Expect([]string{rules[0].Name, rules[1].Name, rules[2].Name}).To(Equal([]string{"alpha", "beta", "gamma"}))

				conditionNames := make([]string, 0, len(rules[0].Conditions))
				for _, condition := range rules[0].Conditions {
					conditionNames = append(conditionNames, condition.(models.ConditionInput).Name)
				}
				Expect(conditionNames).To(Equal([]string{"name", "annotation", "guest_id"}))
			})
		})
	})

	Context("Given a definition with a missing text field", func() {
		// Given a definition whose name, vendor or category is blank
		// When the definition is read
		// Then it is reported with the reason for the matching field
		DescribeTable("should reject the definition",
			func(field string, message string) {
				// Arrange
				definition := importerRule("alpha")
				definition[field] = "   "

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring(message))
			},
			Entry("name", "name", "name is required"),
			Entry("vendor", "vendor", "vendor is required"),
			Entry("category", "category", "category is required"),
		)
	})

	Context("Given a definition without conditions", func() {
		// Given a definition whose condition list is empty or missing
		// When the definition is read
		// Then it is reported against the rule name
		DescribeTable("should reject the definition",
			func(mutate func(map[string]any)) {
				// Arrange
				definition := importerRule("alpha")
				mutate(definition)

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Name).To(Equal("alpha"))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring("has no conditions"))
			},
			Entry("an empty list", func(definition map[string]any) {
				definition["conditions"] = []map[string]any{}
			}),
			Entry("a missing list", func(definition map[string]any) {
				delete(definition, "conditions")
			}),
		)
	})

	Context("Given an expression condition", func() {
		When("the rule is read", func() {
			// Given a condition whose name is padded and whose expression carries several terms
			// When the definition is read
			// Then the name is trimmed and the expression is copied as written
			It("should copy the expression as written", func() {
				// Arrange
				expression := `name = "vm-01" and nic_count >= 2`
				definition := importerRulesWithConditions("alpha", importerExpressionCondition("  name  ", expression))

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Skipped).To(BeZero())
				Expect(rules).To(HaveLen(1))
				Expect(rules[0].Conditions).To(Equal([]any{
					models.ConditionInput{Name: "name", Expression: expression},
				}))
			})
		})

		// Given a condition that is not shaped like exactly one of expression or function
		// When the definition is read
		// Then it is reported through the index of the condition
		DescribeTable("should reject a malformed condition",
			func(condition map[string]any, message string) {
				// Arrange
				definition := importerRulesWithConditions("alpha", condition)

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Err.Error()).To(HavePrefix("condition[0]"))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring(message))
			},
			Entry("both expression and function",
				map[string]any{
					"name":       "name",
					"expression": `Name = "vm-01"`,
					"function":   importerDiskGeometry([]any{2048}, "exact", 0),
				},
				"sets both expression and function"),
			Entry("neither expression nor function",
				map[string]any{"name": "name"},
				"must set either expression or function"),
			Entry("blank condition name",
				map[string]any{"name": "   ", "expression": `Name = "vm-01"`},
				"name is required"),
		)

		// Given a rule whose first condition is valid and whose second one is not
		// When the definition is read
		// Then the error names the second condition
		It("should name the failing condition by its index", func() {
			// Arrange
			definition := importerRulesWithConditions(
				"alpha",
				importerExpressionCondition("name", `Name = "vm-01"`),
				map[string]any{"name": "disk_geometry", "function": map[string]any{"name": "disk_geometry"}},
			)

			// Act
			rules, report, err := readImporterRules(definition)

			// Assert
			Expect(err).NotTo(HaveOccurred())
			Expect(rules).To(BeEmpty())
			Expect(report.Errors).To(HaveLen(1))
			Expect(report.Errors[0].Err.Error()).To(HavePrefix("condition[1]"))
		})
	})

	Context("Given a disk geometry condition", func() {
		When("the rule is read", func() {
			// Given a disk geometry condition in exact mode with padded names and an unsorted disk list
			// When the definition is read
			// Then the payload is mapped and the disk order is preserved
			It("should map the exact mode", func() {
				// Arrange
				definition := importerRulesWithConditions("alpha", map[string]any{
					"name": "disk_geometry",
					"function": map[string]any{
						"name": "  disk_geometry  ",
						"diskGeometry": map[string]any{
							"disks":        []any{4096, 2048},
							"mode":         "  exact  ",
							"toleranceMib": 16,
						},
					},
				})

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Skipped).To(BeZero())
				Expect(rules).To(HaveLen(1))
				Expect(rules[0].Conditions).To(Equal([]any{
					models.ConditionInput{
						Name: "disk_geometry",
						Function: &models.FunctionInput{
							Name: "disk_geometry",
							DiskGeometry: &models.DiskGeometry{
								Disks:     []int64{4096, 2048},
								Tolerance: 16,
								Mode:      models.DiskGeometryExact,
							},
						},
					},
				}))
			})

			// Given a disk geometry condition in superset mode without a tolerance
			// When the definition is read
			// Then the payload carries the superset mode and a zero tolerance
			It("should map the superset mode", func() {
				// Arrange
				definition := importerRulesWithConditions("alpha", map[string]any{
					"name":     "disk_geometry",
					"function": importerDiskGeometry([]any{1024}, "superset", 0),
				})

				// Act
				rules, _, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(HaveLen(1))

				condition, ok := rules[0].Conditions[0].(models.ConditionInput)
				Expect(ok).To(BeTrue())
				Expect(condition.Function).NotTo(BeNil())
				Expect(condition.Function.DiskGeometry).To(Equal(&models.DiskGeometry{
					Disks:     []int64{1024},
					Tolerance: 0,
					Mode:      models.DiskGeometrySuperset,
				}))
			})
		})

		// Given a disk geometry payload that cannot be parsed
		// When the definition is read
		// Then it is reported with the reason for the payload
		DescribeTable("should reject a malformed disk geometry payload",
			func(function map[string]any, message string) {
				// Arrange
				definition := importerRulesWithConditions("alpha", map[string]any{
					"name":     "disk_geometry",
					"function": function,
				})

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(BeEmpty())
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring(message))
			},
			Entry("unknown function", map[string]any{"name": "bogus"}, `unknown function "bogus"`),
			Entry("missing payload", map[string]any{"name": "disk_geometry"}, "requires a diskGeometry payload"),
			Entry("unknown mode", importerDiskGeometry([]any{2048}, "fuzzy", 0), `unknown disk geometry mode "fuzzy"`),
			Entry("no disks", importerDiskGeometry([]any{}, "exact", 0), "requires at least one disk"),
			Entry("zero disk size", importerDiskGeometry([]any{0}, "exact", 0), "must be positive"),
			Entry("negative disk size", importerDiskGeometry([]any{-1}, "exact", 0), "must be positive"),
			Entry("negative tolerance", importerDiskGeometry([]any{2048}, "exact", -1), "must not be negative"),
		)
	})

	// Rule semantics belong to the caller of the importer. These specs pin the
	// boundary: a definition that parses is imported even when the rule it
	// describes could never match a virtual machine.
	Context("Given definitions the importer does not validate", func() {
		When("the rules are read", func() {
			// Given rules with an out of range minMatched and duplicate condition names
			// When the list is read
			// Then all of them are imported as written
			It("should import them as written", func() {
				// Arrange
				below := importerRule("below")
				below["minMatched"] = 0

				above := importerRule("above")
				above["minMatched"] = 5

				duplicate := importerRulesWithConditions(
					"duplicate",
					importerExpressionCondition("name", `Name = "vm-01"`),
					importerExpressionCondition("name", `Name = "vm-02"`),
				)

				// Act
				rules, report, err := readImporterRules(below, above, duplicate)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())
				Expect(rules).To(HaveLen(3))

				byName := make(map[string]models.Rule, len(rules))
				for _, rule := range rules {
					byName[rule.Name] = rule
				}

				Expect(byName["below"].MinMatches).To(BeZero())
				Expect(byName["above"].MinMatches).To(Equal(5))
				Expect(byName["duplicate"].Conditions).To(HaveLen(2))
			})

			// Given a condition the filter package would reject or would not resolve
			// When the definition is read
			// Then the condition is imported as written
			DescribeTable("should import a condition it does not evaluate",
				func(condition map[string]any, expected models.ConditionInput) {
					// Arrange
					definition := importerRulesWithConditions("alpha", condition)

					// Act
					rules, report, err := readImporterRules(definition)

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(report.Skipped).To(BeZero())
					Expect(rules).To(HaveLen(1))
					Expect(rules[0].Conditions).To(Equal([]any{expected}))
				},
				Entry("an expression that does not parse",
					importerExpressionCondition("name", `Name =`),
					models.ConditionInput{Name: "name", Expression: `Name =`}),
				Entry("an expression on an unknown attribute",
					importerExpressionCondition("name", `Bogus = "vm-01"`),
					models.ConditionInput{Name: "name", Expression: `Bogus = "vm-01"`}),
				Entry("an unknown condition name",
					importerExpressionCondition("bogus", `Name = "vm-01"`),
					models.ConditionInput{Name: "bogus", Expression: `Name = "vm-01"`}),
				Entry("a whitespace only expression",
					importerExpressionCondition("name", "   "),
					models.ConditionInput{Name: "name", Expression: "   "}),
			)

			// Given a definition whose members are spelled with upper case letters
			// When the definition is read
			// Then the members are still matched, because member names are case insensitive
			It("should match member names regardless of case", func() {
				// Arrange
				document := `[{"Name": "alpha", "Vendor": "VMware", "Category": "Backup", "OsvVerdict": "supported", ` +
					`"Confidence": "high", "MinMatched": 1, "Conditions": [{"Name": "name", "Expression": "Name = \"vm-01\""}]}]`

				// Act
				rules, report, err := readImporterDocument(document)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Skipped).To(BeZero())
				Expect(rules).To(HaveLen(1))
				Expect(rules[0].Name).To(Equal("alpha"))
				Expect(rules[0].Vendor).To(Equal("VMware"))
				Expect(rules[0].MinMatches).To(Equal(1))
				Expect(rules[0].Conditions).To(HaveLen(1))
			})

			// Given a definition that repeats a member
			// When the document is read
			// Then the whole document is rejected, because a rule is not allowed to repeat a member
			It("should reject a document that repeats a member within a rule", func() {
				// Act
				rules, report, err := readImporterDocument(`[{"name": "alpha", "name": "beta"}]`)

				// Assert
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("duplicate object member name"))
				Expect(rules).To(BeEmpty())
				Expect(report).To(Equal(services.ApplianceRulesImportReport{}))
			})

			// Given a definition that carries a kind and an unknown property
			// When the definition is read
			// Then the kind is not taken from the document and the unknown property is ignored
			It("should ignore the properties it does not know", func() {
				// Arrange
				definition := importerRule("alpha")
				definition["kind"] = "default"
				definition["unknown"] = map[string]any{"nested": true}

				// Act
				rules, report, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Skipped).To(BeZero())
				Expect(rules).To(HaveLen(1))
				Expect(rules[0].RuleKind).To(Equal(models.DefaultRule))
			})

			// Given a definition without a minMatched
			// When the definition is read
			// Then the rule carries a zero minMatched
			It("should default a missing minMatched to zero", func() {
				// Arrange
				definition := importerRule("alpha")
				delete(definition, "minMatched")

				// Act
				rules, _, err := readImporterRules(definition)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(rules).To(HaveLen(1))
				Expect(rules[0].MinMatches).To(BeZero())
			})
		})
	})

	Context("Given a batch with invalid definitions", func() {
		When("the batch is read", func() {
			// Given three invalid definitions between two valid ones
			// When the batch is read
			// Then each invalid definition is reported once, in document order, and the valid ones are returned
			It("should report each invalid definition and keep the valid ones", func() {
				// Arrange
				noVendor := importerRule("no-vendor")
				noVendor["vendor"] = ""

				badVerdict := importerRule("bad-verdict")
				badVerdict["osvVerdict"] = "maybe"

				badCondition := importerRulesWithConditions("bad-condition", map[string]any{"name": "name"})

				// Act
				rules, report, err := readImporterRules(
					importerRule("alpha"),
					noVendor,
					importerRule("beta"),
					badVerdict,
					badCondition,
				)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Total).To(Equal(5))
				Expect(report.Skipped).To(Equal(3))
				Expect(report.Errors).To(HaveLen(3))
				Expect(rules).To(HaveLen(2))
				Expect([]string{rules[0].Name, rules[1].Name}).To(Equal([]string{"alpha", "beta"}))

				reportedNames := make([]string, 0, len(report.Errors))
				for _, importErr := range report.Errors {
					reportedNames = append(reportedNames, importErr.Name)
				}
				Expect(reportedNames).To(Equal([]string{"no-vendor", "bad-verdict", "bad-condition"}))
			})

			// Given a definition whose minMatched is not a number
			// When the batch is read
			// Then the definition is reported by name and the neighbours are still imported
			It("should report a definition whose shape is wrong and keep the others", func() {
				// Arrange
				badShape := importerRule("bad-shape")
				badShape["minMatched"] = "five"

				// Act
				rules, report, err := readImporterRules(importerRule("alpha"), badShape, importerRule("beta"))

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Total).To(Equal(3))
				Expect(report.Skipped).To(Equal(1))
				Expect(report.Errors).To(HaveLen(1))
				Expect(report.Errors[0].Name).To(Equal("bad-shape"))
				Expect(report.Errors[0].Err.Error()).To(ContainSubstring("minMatched"))
				Expect([]string{rules[0].Name, rules[1].Name}).To(Equal([]string{"alpha", "beta"}))
			})

			// Given a definition whose own name cannot be read
			// When the batch is read
			// Then the definition is reported by its position
			DescribeTable("should fall back to the position when the name cannot be read",
				func(name any, expected string) {
					// Arrange
					unnamed := importerRule("unused")
					unnamed["name"] = name

					// Act
					rules, report, err := readImporterRules(importerRule("alpha"), unnamed)

					// Assert
					Expect(err).NotTo(HaveOccurred())
					Expect(report.Total).To(Equal(2))
					Expect(report.Skipped).To(Equal(1))
					Expect(report.Errors[0].Name).To(Equal(expected))
					Expect(rules).To(HaveLen(1))
					Expect(rules[0].Name).To(Equal("alpha"))
				},
				Entry("a number", 42, "rule[1]"),
				Entry("a list", []any{"alpha"}, "rule[1]"),
				Entry("an object", map[string]any{"value": "alpha"}, "rule[1]"),
			)

			// Given two definitions with the same rule name
			// When the batch is read
			// Then both are returned, because deduplication belongs to the service
			It("should keep every occurrence of a duplicated rule name", func() {
				// Arrange
				first := importerRule("duplicate")
				first["vendor"] = "First"

				second := importerRule("duplicate")
				second["vendor"] = "Second"

				// Act
				rules, report, err := readImporterRules(first, second)

				// Assert
				Expect(err).NotTo(HaveOccurred())
				Expect(report.Skipped).To(BeZero())
				Expect(report.Errors).To(BeEmpty())
				Expect(rules).To(HaveLen(2))
				Expect(rules[0].Vendor).To(Equal("First"))
				Expect(rules[1].Vendor).To(Equal("Second"))
			})
		})
	})
})

// importerRule is the smallest definition the importer accepts.
func importerRule(name string) map[string]any {
	return map[string]any{
		"name":       name,
		"vendor":     "VMware",
		"category":   "Backup",
		"osvVerdict": "supported",
		"confidence": "high",
		"minMatched": 1,
		"conditions": []map[string]any{
			{"name": "name", "expression": `Name = "vm-01"`},
		},
	}
}

func importerRulesWithConditions(name string, conditions ...map[string]any) map[string]any {
	definition := importerRule(name)
	definition["conditions"] = conditions

	return definition
}

func importerExpressionCondition(name, expression string) map[string]any {
	return map[string]any{
		"name":       name,
		"expression": expression,
	}
}

func importerDiskGeometry(disks []any, mode string, toleranceMib int) map[string]any {
	return map[string]any{
		"name": "disk_geometry",
		"diskGeometry": map[string]any{
			"disks":        disks,
			"mode":         mode,
			"toleranceMib": toleranceMib,
		},
	}
}

func readImporterRules(defs ...map[string]any) ([]models.Rule, services.ApplianceRulesImportReport, error) {
	payload, err := json.Marshal(defs)
	if err != nil {
		return nil, services.ApplianceRulesImportReport{}, err
	}

	return readImporterDocument(string(payload))
}

func readImporterDocument(document string) ([]models.Rule, services.ApplianceRulesImportReport, error) {
	importer := &services.RuleImporter{}

	return importer.Read(context.Background(), strings.NewReader(document))
}
