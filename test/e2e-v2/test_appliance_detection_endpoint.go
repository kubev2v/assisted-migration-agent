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

var _ = ginkgo.Describe("Appliance detection v2 e2e tests", ginkgo.Ordered, func() {
	var (
		agentSvc     *service.AgentSvc
		collectionID string
		vmID         string
	)

	ginkgo.BeforeAll(func() {
		ginkgo.GinkgoWriter.Println("Starting postgres...")
		err := infraManager.StartPostgres()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start postgres")
		time.Sleep(2 * time.Second)

		ginkgo.GinkgoWriter.Println("Starting vcsim...")
		err = infraManager.StartVcsim()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start vcsim")

		agentSvc = service.DefaultAgentSvc(cfg.AgentAPIUrl)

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
		collectionID = collections.Collections[0].Id

		expression := "name = 'test-vm-01'"
		vms, err := agentSvc.ListVMs(collectionID, &service.VMListParams{ByExpression: &expression})
		gm.Expect(err).ToNot(gm.HaveOccurred())
		gm.Expect(vms.VirtualMachines).To(gm.HaveLen(1), "expected test-vm-01 in the collection")
		vmID = vms.VirtualMachines[0].Id

		ginkgo.GinkgoWriter.Println("Appliance detection endpoint v2 test setup complete")
	})

	ginkgo.AfterAll(func() {
		ginkgo.GinkgoWriter.Println("Cleaning up appliance detection endpoint v2 tests...")
		_ = infraManager.RemoveAgent()
		_ = infraManager.StopVcsim()
		_ = infraManager.StopPostgres()
	})

	ginkgo.Context("detection triggered by rule mutation", func() {
		ginkgo.It("should write evidence for every created rule", func() {
			// Given a collection whose target VM has no detection evidence yet
			evidences, err := agentSvc.ListRuleEvidences(collectionID)
			gm.Expect(err).ToNot(gm.HaveOccurred())

			var baseline int
			for _, virtualMachine := range evidences.VirtualMachines {
				if virtualMachine.Id == vmID {
					baseline = virtualMachine.RuleEvaluation.TotalRuleCount
				}
			}

			// When the first active rule is created
			expression := `Name = 'test-vm-01'`
			first, err := agentSvc.CreateApplianceRule(v2.ApplianceRuleRequest{
				Name:       "e2e-detection-first-" + uuid.NewString()[:8],
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{{Name: "annotation", Expression: &expression}},
			})
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(first.Id).ToNot(gm.BeNil())
			ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(*first.Id) })

			// Then detection reports one evaluated rule on the target VM
			gm.Eventually(func() int {
				evidences, err := agentSvc.ListRuleEvidences(collectionID)
				if err != nil {
					return -1
				}

				for _, virtualMachine := range evidences.VirtualMachines {
					if virtualMachine.Id == vmID {
						return virtualMachine.RuleEvaluation.TotalRuleCount
					}
				}

				return 0
			}, 60*time.Second, 2*time.Second).Should(gm.Equal(baseline + 1))

			// When the second active rule is created
			second, err := agentSvc.CreateApplianceRule(v2.ApplianceRuleRequest{
				Name:       "e2e-detection-second-" + uuid.NewString()[:8],
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{{Name: "annotation", Expression: &expression}},
			})
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(second.Id).ToNot(gm.BeNil())
			ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(*second.Id) })

			// Then detection reports two evaluated rules on the target VM
			gm.Eventually(func() int {
				evidences, err := agentSvc.ListRuleEvidences(collectionID)
				if err != nil {
					return -1
				}

				for _, virtualMachine := range evidences.VirtualMachines {
					if virtualMachine.Id == vmID {
						return virtualMachine.RuleEvaluation.TotalRuleCount
					}
				}

				return 0
			}, 60*time.Second, 2*time.Second).Should(gm.Equal(baseline + 2))

			// When the third active rule is created
			third, err := agentSvc.CreateApplianceRule(v2.ApplianceRuleRequest{
				Name:       "e2e-detection-third-" + uuid.NewString()[:8],
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{{Name: "annotation", Expression: &expression}},
			})
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(third.Id).ToNot(gm.BeNil())
			ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(*third.Id) })

			// Then detection reports three evaluated rules on the target VM
			gm.Eventually(func() int {
				evidences, err := agentSvc.ListRuleEvidences(collectionID)
				if err != nil {
					return -1
				}

				for _, virtualMachine := range evidences.VirtualMachines {
					if virtualMachine.Id == vmID {
						return virtualMachine.RuleEvaluation.TotalRuleCount
					}
				}

				return 0
			}, 60*time.Second, 2*time.Second).Should(gm.Equal(baseline + 3))
		})

		ginkgo.It("should refresh the condition evidence when an active rule is updated", func() {
			// Given an active rule with one condition
			expression := `Name = 'test-vm-01'`
			created, err := agentSvc.CreateApplianceRule(v2.ApplianceRuleRequest{
				Name:       "e2e-detection-update-" + uuid.NewString()[:8],
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{{Name: "annotation", Expression: &expression}},
			})
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(created.Id).ToNot(gm.BeNil())
			ruleID := *created.Id
			ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(ruleID) })

			gm.Eventually(func() int {
				evidences, err := agentSvc.GetVMRuleEvidences(collectionID, vmID)
				if err != nil {
					return -1
				}

				for _, rule := range evidences.Rules {
					if rule.RuleId == ruleID && rule.Conditions != nil {
						return len(*rule.Conditions)
					}
				}

				return 0
			}, 60*time.Second, 2*time.Second).Should(gm.Equal(1))

			// When the rule is updated to two conditions
			annotationExpression := `Name = 'test-vm-01'`
			guestIDExpression := `PowerState = 'poweredOn'`
			_, status, err := agentSvc.UpdateApplianceRule(ruleID, v2.ApplianceRuleRequest{
				Name:       created.Name,
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{
					{Name: "annotation", Expression: &annotationExpression},
					{Name: "guest_id", Expression: &guestIDExpression},
				},
			})
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusOK))

			// Then detection runs again and the rule evidence carries two conditions
			gm.Eventually(func() int {
				evidences, err := agentSvc.GetVMRuleEvidences(collectionID, vmID)
				if err != nil {
					return -1
				}

				for _, rule := range evidences.Rules {
					if rule.RuleId == ruleID && rule.Conditions != nil {
						return len(*rule.Conditions)
					}
				}

				return 0
			}, 60*time.Second, 2*time.Second).Should(gm.Equal(2))

			evidences, err := agentSvc.GetVMRuleEvidences(collectionID, vmID)
			gm.Expect(err).ToNot(gm.HaveOccurred())

			var found int
			for _, rule := range evidences.Rules {
				if rule.RuleId != ruleID {
					continue
				}

				found++
				gm.Expect(rule.TotalConditions).ToNot(gm.BeNil())
				gm.Expect(*rule.TotalConditions).To(gm.Equal(2))
				gm.Expect(rule.Conditions).ToNot(gm.BeNil())
				gm.Expect(*rule.Conditions).To(gm.HaveLen(2))
			}

			gm.Expect(found).To(gm.Equal(1), "expected exactly one evidence row for the updated rule")
		})
	})
})
