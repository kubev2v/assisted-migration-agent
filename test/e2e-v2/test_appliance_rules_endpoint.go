package main

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	ginkgo "github.com/onsi/ginkgo/v2"
	gm "github.com/onsi/gomega"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"

	"github.com/kubev2v/assisted-migration-agent/pkg/e2e/infra"
	"github.com/kubev2v/assisted-migration-agent/test/e2e-v2/service"
)

var _ = ginkgo.Describe("Appliance rules endpoint v2 e2e tests", ginkgo.Ordered, func() {
	var agentSvc *service.AgentSvc

	ginkgo.BeforeAll(func() {
		ginkgo.GinkgoWriter.Println("Starting postgres...")
		err := infraManager.StartPostgres()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start postgres")
		time.Sleep(2 * time.Second)

		agentSvc = service.DefaultAgentSvc(cfg.AgentAPIUrl)

		// Start the simulator only in specs that need a collection.
		agentID := uuid.NewString()
		ginkgo.GinkgoWriter.Printf("Starting agent %s in disconnected mode (v2)...\n", agentID)
		_, err = infraManager.StartAgent(infra.AgentConfig{
			AgentID:        agentID,
			SourceID:       uuid.NewString(),
			Mode:           "disconnected",
			ConsoleURL:     cfg.AgentProxyUrl,
			UpdateInterval: "1s",
			APIVersion:     "v2",
		})
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start agent")

		gm.Eventually(func() error {
			_, err := agentSvc.Status()
			return err
		}, 30*time.Second, 1*time.Second).Should(gm.BeNil(), "agent did not become ready")

		ginkgo.GinkgoWriter.Println("Appliance rules endpoint v2 test setup complete")
	})

	ginkgo.AfterAll(func() {
		ginkgo.GinkgoWriter.Println("Cleaning up appliance rules endpoint v2 tests...")
		_ = infraManager.RemoveAgent()
		_ = infraManager.StopPostgres()
	})

	// The agent database survives the whole suite, so every spec uses its own
	// rule name and deletes what it created.
	uniqueRuleName := func(prefix string) string {
		return "e2e-" + prefix + "-" + uuid.NewString()[:8]
	}

	// ruleRequest builds a valid request. A spec changes the field it cares about.
	ruleRequest := func(name string) v2.ApplianceRuleRequest {
		expression := `Name = 'e2e'`

		return v2.ApplianceRuleRequest{
			Name:       name,
			Vendor:     "E2E",
			Category:   "e2e",
			OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
			Confidence: v2.ApplianceRuleRequestConfidenceHigh,
			MinMatched: json.Number("1"),
			Conditions: []v2.ApplianceRuleCondition{{
				Name:       "annotation",
				Expression: &expression,
			}},
		}
	}

	geometryCondition := func(disks []json.Number, mode v2.DiskGeometryConditionMode, tolerance json.Number) v2.ApplianceRuleCondition {
		return v2.ApplianceRuleCondition{
			Name: "disk_geometry",
			Function: &v2.ApplianceRuleFunction{
				Name: "disk_geometry",
				DiskGeometry: &v2.DiskGeometryCondition{
					Disks:        disks,
					Mode:         mode,
					ToleranceMib: tolerance,
				},
			},
		}
	}

	createRule := func(req v2.ApplianceRuleRequest) string {
		created, err := agentSvc.CreateApplianceRule(req)
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to create rule")
		gm.Expect(created.Id).ToNot(gm.BeNil(), "created rule has no id")

		id := *created.Id
		ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(id) })

		return id
	}

	ginkgo.Context("Listing", func() {
		// Given an agent with at least one custom rule
		// When the rules are listed
		// Then the created rule is in the list with a kind of custom
		ginkgo.It("should list the created rule", func() {
			// Arrange
			name := uniqueRuleName("list")
			createRule(ruleRequest(name))

			// Act
			result, err := agentSvc.ListApplianceRules()

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(result.Rules).ToNot(gm.BeNil())

			names := make([]string, 0, len(result.Rules))
			for _, rule := range result.Rules {
				gm.Expect(rule.Id).ToNot(gm.BeNil(), "rule %q has no id", rule.Name)
				names = append(names, rule.Name)
			}
			gm.Expect(names).To(gm.ContainElement(name))
		})
	})

	ginkgo.Context("Creating", func() {
		// Given a rule with an expression condition
		// When it is created
		// Then it is stored as a custom rule and returned with a server assigned id
		ginkgo.It("should create a custom rule", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("create"))

			// Act
			created, err := agentSvc.CreateApplianceRule(req)

			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(created.Id).ToNot(gm.BeNil())
			ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(*created.Id) })

			// Assert
			gm.Expect(created.Kind).To(gm.Equal(v2.ApplianceRuleKindCustom))
			gm.Expect(created.Name).To(gm.Equal(req.Name))
			gm.Expect(created.Vendor).To(gm.Equal("E2E"))
			gm.Expect(created.Category).To(gm.Equal("e2e"))
			gm.Expect(created.OsvVerdict).To(gm.Equal(v2.ApplianceRuleOsvVerdictSupported))
			gm.Expect(created.Confidence).To(gm.Equal(v2.ApplianceRuleConfidenceHigh))
			gm.Expect(created.MinMatched).To(gm.Equal(json.Number("1")))
			gm.Expect(created.Conditions).To(gm.Equal(req.Conditions))
		})

		// Given a rule whose condition carries a disk geometry payload
		// When it is created and read back
		// Then the disk sizes, the mode and the tolerance survive the round trip
		ginkgo.It("should keep the disk geometry payload", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("geometry"))
			req.Conditions = []v2.ApplianceRuleCondition{
				geometryCondition([]json.Number{"20480", "40960"}, v2.Superset, json.Number("512")),
			}

			// Act
			id := createRule(req)

			// Assert
			stored, err := agentSvc.GetApplianceRule(id)
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(stored.Conditions).To(gm.Equal(req.Conditions))
		})

		// Given a request body with one rule broken
		// When each one is posted
		// Then the request is rejected and the response says why
		ginkgo.DescribeTable("rejects an invalid rule",
			func(body, wanted string) {
				// Act
				status, responseBody, err := agentSvc.CreateApplianceRuleRaw([]byte(body))

				// Assert
				gm.Expect(err).ToNot(gm.HaveOccurred())
				gm.Expect(status).To(gm.Equal(400))
				gm.Expect(responseBody).To(gm.ContainSubstring(wanted))
			},
			ginkgo.Entry("a blank name", `{
				"name": "   ",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "annotation", "expression": "Name = 'e2e'"}]
			}`, "name must not be blank"),
			ginkgo.Entry("a blank vendor", `{
				"name": "e2e-reject",
				"vendor": "   ",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "annotation", "expression": "Name = 'e2e'"}]
			}`, "vendor must not be blank"),
			ginkgo.Entry("a blank category", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "   ",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "annotation", "expression": "Name = 'e2e'"}]
			}`, "category must not be blank"),
			ginkgo.Entry("an unknown condition name", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "cpu", "expression": "Name = 'e2e'"}]
			}`, "unknown condition"),
			ginkgo.Entry("an expression that does not parse", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "annotation", "expression": "Name ="}]
			}`, "invalid expression"),
			ginkgo.Entry("a blank condition name", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "   ", "expression": "Name = 'e2e'"}]
			}`, "condition[0]: name must not be blank"),
			ginkgo.Entry("an empty expression", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "annotation", "expression": "   "}]
			}`, "expression is empty"),
			ginkgo.Entry("a condition with both an expression and a function", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"expression": "Name = 'e2e'",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [20480], "mode": "exact", "toleranceMib": 0}
					}
				}]
			}`, "exactly one of expression or function must be set"),
			ginkgo.Entry("a condition with neither an expression nor a function", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{"name": "annotation"}]
			}`, "exactly one of expression or function must be set"),
			ginkgo.Entry("two conditions with the same name", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [
					{"name": "annotation", "expression": "Name = 'e2e'"},
					{"name": "annotation", "expression": "Name = 'other'"}
				]
			}`, "duplicate condition name"),
			ginkgo.Entry("minMatched above the condition count", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 2,
				"conditions": [{"name": "annotation", "expression": "Name = 'e2e'"}]
			}`, "minMatched is 2 but the rule has 1 conditions"),
			ginkgo.Entry("minMatched below one", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 0,
				"conditions": [{"name": "annotation", "expression": "Name = 'e2e'"}]
			}`, "minMatched must be at least 1"),
			ginkgo.Entry("a negative tolerance", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [20480], "mode": "exact", "toleranceMib": -1}
					}
				}]
			}`, "tolerance must be zero or greater"),
			ginkgo.Entry("a tolerance above the int32 range", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [20480], "mode": "exact", "toleranceMib": 4294967296}
					}
				}]
			}`, "tolerance should be an int32"),
			ginkgo.Entry("a zero disk size", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [0], "mode": "exact", "toleranceMib": 0}
					}
				}]
			}`, "must be positive"),
			ginkgo.Entry("a negative disk size", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [-20480], "mode": "exact", "toleranceMib": 0}
					}
				}]
			}`, "must be positive"),
			ginkgo.Entry("a disk size smaller than the tolerance", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [1024], "mode": "exact", "toleranceMib": 4096}
					}
				}]
			}`, "must be greater than the tolerance"),
			ginkgo.Entry("no disk sizes", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [], "mode": "exact", "toleranceMib": 0}
					}
				}]
			}`, "disks"),
			ginkgo.Entry("an unknown disk geometry mode", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": [{
					"name": "disk_geometry",
					"function": {
						"name": "disk_geometry",
						"diskGeometry": {"disks": [20480], "mode": "loose", "toleranceMib": 0}
					}
				}]
			}`, "value is not one of the allowed values"),
			ginkgo.Entry("a fractional condition count", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1.5,
				"conditions": [{"name": "annotation", "expression": "Name = 'e2e'"}]
			}`, "value must be an integer"),
			ginkgo.Entry("no conditions", `{
				"name": "e2e-reject",
				"vendor": "E2E",
				"category": "e2e",
				"osvVerdict": "supported",
				"confidence": "high",
				"minMatched": 1,
				"conditions": []
			}`, "conditions"),
		)

		// Given a name that is already stored
		// When another rule with the same name is created
		// Then the duplicate is rejected
		ginkgo.It("should reject a duplicate rule name", func() {
			// Arrange
			name := uniqueRuleName("duplicate")
			createRule(ruleRequest(name))

			// Act
			_, err := agentSvc.CreateApplianceRule(ruleRequest(name))

			// Assert
			gm.Expect(err).To(gm.HaveOccurred())
			gm.Expect(err.Error()).To(gm.ContainSubstring("already exists"))
		})
	})

	ginkgo.Context("Reading", func() {
		// Given a stored rule
		// When it is read by id
		// Then every field the client sent is returned
		ginkgo.It("should return the stored rule", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("read"))
			id := createRule(req)

			// Act
			stored, err := agentSvc.GetApplianceRule(id)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(stored.Id).To(gm.HaveValue(gm.Equal(id)))
			gm.Expect(stored.Name).To(gm.Equal(req.Name))
			gm.Expect(stored.Vendor).To(gm.Equal(req.Vendor))
			gm.Expect(stored.Category).To(gm.Equal(req.Category))
			gm.Expect(stored.Kind).To(gm.Equal(v2.ApplianceRuleKindCustom))
			gm.Expect(stored.Conditions).To(gm.Equal(req.Conditions))
		})

		// Given no rule with the requested id
		// When it is read by id
		// Then the response is a not found
		ginkgo.It("should return 404 for an unknown id", func() {
			// Act
			status, err := agentSvc.GetApplianceRuleRaw("4040")

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(404))
		})

		// Given an id that is not a number
		// When it is read by id
		// Then the response is a bad request
		ginkgo.It("should return 400 for an id that is not a number", func() {
			// Act
			status, err := agentSvc.GetApplianceRuleRaw("not-a-number")

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(400))
		})
	})

	ginkgo.Context("Replacing", func() {
		// Given a stored rule
		// When it is replaced with a different condition set
		// Then the rule is updated and the old condition is gone
		ginkgo.It("should replace the whole condition set", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("replace"))
			id := createRule(req)

			replacement := req
			replacement.Conditions = []v2.ApplianceRuleCondition{
				geometryCondition([]json.Number{"20480"}, v2.Exact, json.Number("0")),
			}

			// Act
			updated, status, err := agentSvc.UpdateApplianceRule(id, replacement)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(200))
			gm.Expect(updated.Id).To(gm.HaveValue(gm.Equal(id)))
			gm.Expect(updated.Conditions).To(gm.Equal(replacement.Conditions))
		})

		// Given an id no rule has
		// When it is replaced
		// Then a rule is created and the response carries a server assigned id
		ginkgo.It("should create the rule when the id is unknown", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("upsert"))

			// Act
			created, status, err := agentSvc.UpdateApplianceRule("999999", req)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(201))
			gm.Expect(created.Id).ToNot(gm.BeNil())
			ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(*created.Id) })

			gm.Expect(*created.Id).ToNot(gm.Equal("999999"))
			gm.Expect(created.Name).To(gm.Equal(req.Name))
		})

		// Given an invalid body
		// When a stored rule is replaced
		// Then the request is rejected and the stored rule is left alone
		ginkgo.It("should keep the stored rule when the body is invalid", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("replace-invalid"))
			id := createRule(req)

			invalid := req
			invalid.MinMatched = json.Number("0")
			raw, err := json.Marshal(invalid)
			gm.Expect(err).ToNot(gm.HaveOccurred())

			// Act
			status, body, err := agentSvc.UpdateApplianceRuleRaw(id, raw)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(400))
			gm.Expect(body).To(gm.ContainSubstring("minMatched must be at least 1"))

			unchanged, err := agentSvc.GetApplianceRule(id)
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(unchanged.MinMatched).To(gm.Equal(json.Number("1")))
			gm.Expect(unchanged.Conditions).To(gm.Equal(req.Conditions))
		})

		// Given a name that another rule already uses
		// When a rule is renamed to it
		// Then the rename is rejected
		ginkgo.It("should reject renaming to a name that is taken", func() {
			// Arrange
			taken := uniqueRuleName("taken")
			createRule(ruleRequest(taken))

			req := ruleRequest(uniqueRuleName("rename"))
			id := createRule(req)

			renamed := req
			renamed.Name = taken

			// Act
			_, status, err := agentSvc.UpdateApplianceRule(id, renamed)

			// Assert
			gm.Expect(err).To(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(400))
			gm.Expect(err.Error()).To(gm.ContainSubstring("already exists"))
		})

		// Given an id that is not a positive number
		// When it is replaced
		// Then the request is rejected instead of creating a rule
		ginkgo.DescribeTable("rejects an id that is not a positive number",
			func(ruleID string) {
				// Arrange
				raw, err := json.Marshal(ruleRequest(uniqueRuleName("bad-id")))
				gm.Expect(err).ToNot(gm.HaveOccurred())

				// Act
				status, body, err := agentSvc.UpdateApplianceRuleRaw(ruleID, raw)

				// Assert
				gm.Expect(err).ToNot(gm.HaveOccurred())
				gm.Expect(status).To(gm.Equal(400))
				gm.Expect(body).To(gm.ContainSubstring("invalid rule ID"))
			},
			ginkgo.Entry("not a number", "not-a-number"),
			ginkgo.Entry("zero", "0"),
			ginkgo.Entry("negative", "-3"),
		)
	})

	ginkgo.Context("Activating", func() {
		// Given a stored active rule
		// When it is deactivated, read back and activated again
		// Then the flag follows the patch and the rest of the rule is untouched
		ginkgo.It("should toggle the active flag", func() {
			// Arrange
			req := ruleRequest(uniqueRuleName("activate"))
			id := createRule(req)

			// Act
			deactivated, status, err := agentSvc.ActivateApplianceRule(id, false)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(200))
			gm.Expect(deactivated.Active).To(gm.BeFalse())

			stored, err := agentSvc.GetApplianceRule(id)
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(stored.Active).To(gm.BeFalse())
			gm.Expect(stored.Name).To(gm.Equal(req.Name))
			gm.Expect(stored.Conditions).To(gm.HaveLen(1))

			// Act
			activated, status, err := agentSvc.ActivateApplianceRule(id, true)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(200))
			gm.Expect(activated.Active).To(gm.BeTrue())
		})

		// Given no rule with the requested id
		// When it is deactivated
		// Then the response is not found
		ginkgo.It("should return 404 for an unknown id", func() {
			// Act
			_, status, err := agentSvc.ActivateApplianceRule("4040", false)

			// Assert
			gm.Expect(err).To(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(404))
		})
	})

	ginkgo.Context("Deleting", func() {
		// Given a stored rule
		// When it is deleted
		// Then the id answers 404 and deleting it again is not an error
		ginkgo.It("should delete the rule and be idempotent", func() {
			// Arrange
			id := createRule(ruleRequest(uniqueRuleName("delete")))

			// Act
			status, err := agentSvc.DeleteApplianceRule(id)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(204))

			goneStatus, err := agentSvc.GetApplianceRuleRaw(id)
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(goneStatus).To(gm.Equal(404))

			againStatus, err := agentSvc.DeleteApplianceRule(id)
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(againStatus).To(gm.Equal(204))
		})
	})

	ginkgo.Context("With saved detection evidence", func() {
		ginkgo.It("removes saved evidence when a rule is disabled or deleted", func() {
			err := infraManager.StartVcsim()
			gm.Expect(err).NotTo(gm.HaveOccurred(), "failed to start vcsim")
			ginkgo.DeferCleanup(infraManager.StopVcsim)

			ginkgo.GinkgoWriter.Println("Storing credentials...")
			_, err = agentSvc.StoreCredentials(infra.VcsimURL, infra.VcsimUsername, infra.VcsimPassword)
			gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to store credentials")

			ginkgo.GinkgoWriter.Println("Starting collector...")
			_, err = agentSvc.StartCollector()
			gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start collector")

			gm.Eventually(func() int {
				collections, err := agentSvc.ListCollections()
				if err != nil {
					return 0
				}
				return len(collections.Collections)
			}, 120*time.Second, 2*time.Second).Should(gm.Equal(1), "expected exactly one collection")

			collections, err := agentSvc.ListCollections()
			gm.Expect(err).ToNot(gm.HaveOccurred())
			collectionID := collections.Collections[0].Id

			expression := "name = 'test-vm-01'"
			vms, err := agentSvc.ListVMs(collectionID, &service.VMListParams{ByExpression: &expression})
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(vms.VirtualMachines).To(gm.HaveLen(1), "expected test-vm-01 in the collection")
			vmID := vms.VirtualMachines[0].Id

			request := ruleRequest(uniqueRuleName("evidence-removal"))
			request.Conditions = []v2.ApplianceRuleCondition{{Name: "annotation", Expression: &expression}}
			ruleID := createRule(request)

			verdict := func() (v2.RuleEvidenceResult, error) {
				evidence, err := agentSvc.GetVMRuleEvidences(collectionID, vmID)
				if err != nil {
					return "", err
				}

				for _, rule := range evidence.Rules {
					if rule.RuleId == ruleID {
						return rule.Result, nil
					}
				}

				return "", nil
			}
			gm.Eventually(verdict, 60*time.Second, 2*time.Second).Should(gm.Equal(v2.RuleEvidenceResultMatched))

			_, status, err := agentSvc.ActivateApplianceRule(ruleID, false)
			gm.Expect(err).NotTo(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusOK))
			gm.Expect(verdict()).To(gm.BeEmpty())

			_, status, err = agentSvc.ActivateApplianceRule(ruleID, true)
			gm.Expect(err).NotTo(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusOK))
			gm.Eventually(verdict, 60*time.Second, 2*time.Second).Should(gm.Equal(v2.RuleEvidenceResultMatched))

			inactive := false
			request.Active = &inactive
			_, status, err = agentSvc.UpdateApplianceRule(ruleID, request)
			gm.Expect(err).NotTo(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusOK))
			gm.Expect(verdict()).To(gm.BeEmpty())

			_, status, err = agentSvc.ActivateApplianceRule(ruleID, true)
			gm.Expect(err).NotTo(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusOK))
			gm.Eventually(verdict, 60*time.Second, 2*time.Second).Should(gm.Equal(v2.RuleEvidenceResultMatched))

			status, err = agentSvc.DeleteApplianceRule(ruleID)
			gm.Expect(err).NotTo(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusNoContent))
			gm.Expect(verdict()).To(gm.BeEmpty())
		})
	})
})
