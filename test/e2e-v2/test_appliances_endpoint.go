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
	"github.com/kubev2v/assisted-migration-agent/pkg/e2e/vcsim"
	"github.com/kubev2v/assisted-migration-agent/test/e2e-v2/service"
)

var _ = ginkgo.Describe("Appliances endpoint v2 e2e tests", ginkgo.Ordered, func() {
	var (
		agentSvc     *service.AgentSvc
		collectionID string
	)

	ginkgo.BeforeAll(func() {
		ginkgo.GinkgoWriter.Println("Starting postgres...")
		err := infraManager.StartPostgres()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start postgres")
		time.Sleep(2 * time.Second)

		ginkgo.GinkgoWriter.Println("Starting vcsim...")
		err = infraManager.StartVcsim()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start vcsim")
		if cfg.InfraMode == "container" {
			_, err = infraManager.AddVMs([]vcsim.VM{
				{
					Name:         "appliance-datasync-a",
					VAppProducts: []vcsim.VAppProduct{{Key: 1, Name: "DataSync", Vendor: "AWS", Version: "2.0"}},
				},
				{
					Name:         "appliance-datasync-b",
					VAppProducts: []vcsim.VAppProduct{{Key: 1, Name: "DataSync", Vendor: "AWS", Version: "2.0"}},
				},
				{
					Name:         "appliance-bigip",
					VAppProducts: []vcsim.VAppProduct{{Key: 1, Name: "BIG-IP", Vendor: "F5", Version: "17.1"}},
				},
				{
					Name: "appliance-none",
				},
			})
			gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to add appliance VMs")
		}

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
			ginkgo.GinkgoWriter.Printf("Collections: %d\n", len(collections.Collections))
			return len(collections.Collections)
		}, 120*time.Second, 2*time.Second).Should(gm.BeNumerically(">", 0), "expected at least 1 collection")

		collections, err := agentSvc.ListCollections()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to list collections")
		collectionID = collections.Collections[0].Id
		ginkgo.GinkgoWriter.Printf("Using collection: %s\n", collectionID)

		ginkgo.GinkgoWriter.Println("Appliances endpoint v2 test setup complete")
	})

	ginkgo.AfterAll(func() {
		ginkgo.GinkgoWriter.Println("Cleaning up appliances endpoint v2 tests...")
		_ = infraManager.RemoveAgent()
		_ = infraManager.StopVcsim()
		_ = infraManager.StopPostgres()
	})

	findAppliance := func(appliances v2.ApplianceEvidenceListResponse, name string) v2.ApplianceEvidence {
		for _, appliance := range appliances {
			if appliance.Name == name {
				return appliance
			}
		}
		ginkgo.Fail("appliance not found: " + name)
		return v2.ApplianceEvidence{}
	}

	ginkgo.Context("Collection appliances", func() {
		ginkgo.BeforeEach(func() {
			if cfg.InfraMode != "container" {
				ginkgo.Skip("appliance fixtures require mutable vcsim")
			}
		})

		ginkgo.It("should group the same product across its VMs", func() {
			// Act
			result, err := agentSvc.ListAppliances(collectionID)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())

			dataSync := findAppliance(result, "DataSync")
			gm.Expect(dataSync.Vendor).To(gm.Equal("AWS"))
			gm.Expect(dataSync.Version).To(gm.Equal("2.0"))
			gm.Expect(dataSync.RuleConfidence).To(gm.Equal(3))
			gm.Expect(dataSync.VmCount).To(gm.Equal(2))

			vmNames := make([]string, 0, len(dataSync.Vms))
			for _, vm := range dataSync.Vms {
				vmNames = append(vmNames, vm.Name)
			}
			gm.Expect(vmNames).To(gm.ConsistOf("appliance-datasync-a", "appliance-datasync-b"))
		})

		ginkgo.It("should return the VM for a single-VM appliance", func() {
			// Act
			result, err := agentSvc.ListAppliances(collectionID)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())

			bigIP := findAppliance(result, "BIG-IP")
			gm.Expect(bigIP.Vendor).To(gm.Equal("F5"))
			gm.Expect(bigIP.Version).To(gm.Equal("17.1"))
			gm.Expect(bigIP.VmCount).To(gm.Equal(1))
			gm.Expect(bigIP.Vms).To(gm.HaveLen(1))
			gm.Expect(bigIP.Vms[0].Name).To(gm.Equal("appliance-bigip"))
		})

		ginkgo.It("should not include VMs without vApp products", func() {
			// Act
			result, err := agentSvc.ListAppliances(collectionID)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())

			for _, appliance := range result {
				for _, vm := range appliance.Vms {
					gm.Expect(vm.Name).ToNot(gm.Equal("appliance-none"),
						"appliance %q should not include a VM without products", appliance.Name)
				}
			}
		})
	})

	ginkgo.Context("Group appliances", func() {
		ginkgo.BeforeEach(func() {
			if cfg.InfraMode != "container" {
				ginkgo.Skip("appliance fixtures require mutable vcsim")
			}
		})

		ginkgo.It("should return appliances for a group matching all VMs", func() {
			// Arrange
			group, err := agentSvc.CreateGroup("all-vms-appliances", "memory > 0", "")
			gm.Expect(err).ToNot(gm.HaveOccurred())
			defer func() { _, _ = agentSvc.DeleteGroup(group.Id) }()

			// Act
			groupAppliances, err := agentSvc.ListGroupAppliances(group.Id)
			gm.Expect(err).ToNot(gm.HaveOccurred())

			allAppliances, err := agentSvc.ListAppliances(collectionID)
			gm.Expect(err).ToNot(gm.HaveOccurred())

			// Assert
			gm.Expect(groupAppliances).To(gm.HaveLen(len(allAppliances)))
		})

		ginkgo.It("should return empty appliances for a group with no matching VMs", func() {
			// Arrange
			group, err := agentSvc.CreateGroup("no-vms-appliances", "memory > 999999999", "")
			gm.Expect(err).ToNot(gm.HaveOccurred())
			defer func() { _, _ = agentSvc.DeleteGroup(group.Id) }()

			// Act
			result, err := agentSvc.ListGroupAppliances(group.Id)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(result).ToNot(gm.BeNil())
			gm.Expect(result).To(gm.BeEmpty())
		})

		ginkgo.It("should return the appliance of the group's VM", func() {
			// Arrange
			group, err := agentSvc.CreateGroup("single-vm-appliances", "name = 'appliance-datasync-a'", "")
			gm.Expect(err).ToNot(gm.HaveOccurred())
			defer func() { _, _ = agentSvc.DeleteGroup(group.Id) }()

			// Act
			result, err := agentSvc.ListGroupAppliances(group.Id)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(result).To(gm.HaveLen(1))
			dataSync := findAppliance(result, "DataSync")
			gm.Expect(dataSync.VmCount).To(gm.Equal(1))
			gm.Expect(dataSync.Vms).To(gm.HaveLen(1))
			gm.Expect(dataSync.Vms[0].Name).To(gm.Equal("appliance-datasync-a"))
		})

		ginkgo.It("should return empty appliances for a group whose VMs have none", func() {
			// Arrange
			group, err := agentSvc.CreateGroup("no-product-appliances", "name = 'appliance-none'", "")
			gm.Expect(err).ToNot(gm.HaveOccurred())
			defer func() { _, _ = agentSvc.DeleteGroup(group.Id) }()

			// Act
			result, err := agentSvc.ListGroupAppliances(group.Id)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(result).ToNot(gm.BeNil())
			gm.Expect(result).To(gm.BeEmpty())
		})
	})

	ginkgo.Context("Detection", func() {
		ginkgo.BeforeEach(func() {
			if cfg.InfraMode != "container" {
				ginkgo.Skip("appliance detection fixtures require mutable vcsim")
			}
		})

		// Given an agent without appliance rules
		// When detection is started
		// Then the request is rejected because there is nothing to evaluate
		ginkgo.It("should reject detection when no rules exist", func() {
			// Act
			status, body, err := agentSvc.DetectAppliancesRaw(collectionID, nil)

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(status).To(gm.Equal(http.StatusBadRequest))
			gm.Expect(body).To(gm.ContainSubstring("appliance rules are missing"))
		})

		// Given two custom rules matching the fixture VMs
		// When detection runs for the appliance VMs only
		// Then the detected appliances carry per-VM confidence and the
		// remaining VM is reported as undetected
		ginkgo.It("should detect appliances and report undetected VMs", func() {
			// Arrange
			dataSyncRuleName := "e2e-datasync-" + uuid.NewString()[:8]
			bigIPRuleName := "e2e-bigip-" + uuid.NewString()[:8]

			createRule := func(req v2.ApplianceRuleRequest) {
				created, err := agentSvc.CreateApplianceRule(req)
				gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to create rule")
				gm.Expect(created.Id).ToNot(gm.BeNil(), "created rule has no id")

				id := *created.Id
				ginkgo.DeferCleanup(func() { _, _ = agentSvc.DeleteApplianceRule(id) })
			}

			dataSyncExpression := `Name ~ /^appliance-datasync-/`
			createRule(v2.ApplianceRuleRequest{
				Name:       dataSyncRuleName,
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{{
					Name:       "annotation",
					Expression: &dataSyncExpression,
				}},
			})

			bigIPExpression := `Name = 'appliance-bigip'`
			createRule(v2.ApplianceRuleRequest{
				Name:       bigIPRuleName,
				Vendor:     "E2E",
				Category:   "e2e",
				OsvVerdict: v2.ApplianceRuleRequestOsvVerdictSupported,
				Confidence: v2.ApplianceRuleRequestConfidenceHigh,
				MinMatched: json.Number("1"),
				Conditions: []v2.ApplianceRuleCondition{{
					Name:       "annotation",
					Expression: &bigIPExpression,
				}},
			})

			filter := `Name ~ /^appliance-/`

			// Act
			result, err := agentSvc.DetectAppliances(collectionID, &v2.ApplianceDetectionRequest{FilterExpression: filter})

			// Assert
			gm.Expect(err).ToNot(gm.HaveOccurred())
			gm.Expect(result.Detected).To(gm.HaveLen(2))

			dataSync := findAppliance(result.Detected, dataSyncRuleName)
			gm.Expect(dataSync.RuleConfidence).To(gm.Equal(3))
			gm.Expect(dataSync.VmCount).To(gm.Equal(2))

			vmNames := make([]string, 0, len(dataSync.Vms))
			for _, vm := range dataSync.Vms {
				gm.Expect(vm.ComputedConfidence).To(gm.Equal(3))
				vmNames = append(vmNames, vm.Name)
			}
			gm.Expect(vmNames).To(gm.ConsistOf("appliance-datasync-a", "appliance-datasync-b"))

			bigIP := findAppliance(result.Detected, bigIPRuleName)
			gm.Expect(bigIP.RuleConfidence).To(gm.Equal(3))
			gm.Expect(bigIP.VmCount).To(gm.Equal(1))
			gm.Expect(bigIP.Vms).To(gm.HaveLen(1))
			gm.Expect(bigIP.Vms[0].Name).To(gm.Equal("appliance-bigip"))
			gm.Expect(bigIP.Vms[0].ComputedConfidence).To(gm.Equal(3))

			gm.Expect(result.UndetectedVmCount).To(gm.Equal(1))
			gm.Expect(result.UndetectedVms).To(gm.HaveLen(1))
			gm.Expect(result.UndetectedVms[0].Name).To(gm.Equal("appliance-none"))
			gm.Expect(result.UndetectedVms[0].Id).ToNot(gm.BeEmpty())
		})
	})
})
