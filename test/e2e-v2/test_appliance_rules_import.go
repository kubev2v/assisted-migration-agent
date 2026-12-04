package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	ginkgo "github.com/onsi/ginkgo/v2"
	gm "github.com/onsi/gomega"

	v2 "github.com/kubev2v/assisted-migration-agent/agent/api/v2"

	"github.com/kubev2v/assisted-migration-agent/pkg/e2e/infra"
	"github.com/kubev2v/assisted-migration-agent/test/e2e-v2/service"
)

var _ = ginkgo.Describe("Appliance rules JSON import v2 e2e tests", ginkgo.Ordered, func() {
	var (
		agentSvc     *service.AgentSvc
		rulesDir     string
		importedName string
	)

	ginkgo.BeforeAll(func() {
		if cfg.InfraMode != "container" {
			return
		}

		ginkgo.GinkgoWriter.Println("Starting postgres...")
		err := infraManager.StartPostgres()
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start postgres")
		time.Sleep(2 * time.Second)

		rulesDir, err = os.MkdirTemp("", "appliance-rules-import-*")
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to create rules temp dir")

		importedName = "e2e-import-" + uuid.NewString()[:8]

		definition := []map[string]any{{
			"name":       importedName,
			"vendor":     "E2E",
			"category":   "e2e",
			"osvVerdict": "supported",
			"confidence": "high",
			"minMatched": 1,
			"conditions": []map[string]any{{
				"name":       "annotation",
				"expression": "Name = 'e2e'",
			}},
		}}

		data, err := json.MarshalIndent(definition, "", "  ")
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to marshal rules file")

		rulesFile := filepath.Join(rulesDir, "appliance-rules.json")
		gm.Expect(os.WriteFile(rulesFile, data, 0o644)).To(gm.Succeed(), "failed to write rules file")

		agentSvc = service.DefaultAgentSvc(cfg.AgentAPIUrl)

		agentID := uuid.NewString()
		ginkgo.GinkgoWriter.Printf("Starting agent %s in disconnected mode (v2)...\n", agentID)
		_, err = infraManager.StartAgent(infra.AgentConfig{
			AgentID:            agentID,
			SourceID:           uuid.NewString(),
			Mode:               "disconnected",
			ConsoleURL:         cfg.AgentProxyUrl,
			UpdateInterval:     "1s",
			APIVersion:         "v2",
			ApplianceRulesFile: rulesFile,
		})
		gm.Expect(err).ToNot(gm.HaveOccurred(), "failed to start agent")

		gm.Eventually(func() error {
			_, err := agentSvc.Status()
			return err
		}, 30*time.Second, 1*time.Second).Should(gm.BeNil(), "agent did not become ready")
	})

	ginkgo.BeforeEach(func() {
		if cfg.InfraMode != "container" {
			ginkgo.Skip("appliance rules JSON import requires container mode")
		}
	})

	ginkgo.AfterAll(func() {
		if cfg.InfraMode != "container" {
			return
		}

		ginkgo.GinkgoWriter.Println("Cleaning up appliance rules JSON import v2 tests...")
		_ = infraManager.RemoveAgent()
		_ = infraManager.StopPostgres()
		_ = os.RemoveAll(rulesDir)
	})

	findRule := func(name string) *v2.ApplianceRule {
		result, err := agentSvc.ListApplianceRules()
		gm.Expect(err).ToNot(gm.HaveOccurred())

		for i := range result.Rules {
			if result.Rules[i].Name == name {
				return &result.Rules[i]
			}
		}

		return nil
	}

	// Given an agent started with a JSON rules file through AGENT_APPLIANCE_RULES
	// When the rules are listed
	// Then the imported rule is present and marked as default
	ginkgo.It("should import default rules from the JSON file at startup", func() {
		// Act
		imported := findRule(importedName)

		// Assert
		gm.Expect(imported).ToNot(gm.BeNil(), "imported rule %q not found", importedName)
		gm.Expect(imported.Kind).To(gm.Equal(v2.ApplianceRuleKindDefault))
		gm.Expect(imported.Vendor).To(gm.Equal("E2E"))
		gm.Expect(imported.Category).To(gm.Equal("e2e"))
		gm.Expect(imported.OsvVerdict).To(gm.Equal(v2.ApplianceRuleOsvVerdictSupported))
		gm.Expect(imported.Confidence).To(gm.Equal(v2.ApplianceRuleConfidenceHigh))
		gm.Expect(imported.MinMatched.String()).To(gm.Equal("1"))
		gm.Expect(imported.Conditions).To(gm.HaveLen(1))
		gm.Expect(imported.Conditions[0].Name).To(gm.Equal("annotation"))
		gm.Expect(imported.Conditions[0].Expression).ToNot(gm.BeNil())
		gm.Expect(*imported.Conditions[0].Expression).To(gm.Equal("Name = 'e2e'"))
	})

	// Given an agent that already imported the file at startup
	// When the agent restarts and imports the same file again
	// Then the rule is updated in place: it keeps its id and is not duplicated
	ginkgo.It("should upsert the rule when the same file is imported again", func() {
		// Arrange
		before := findRule(importedName)
		gm.Expect(before).ToNot(gm.BeNil(), "imported rule %q not found", importedName)
		gm.Expect(before.Id).ToNot(gm.BeNil(), "imported rule has no id")
		originalID := *before.Id

		// Act
		gm.Expect(infraManager.RestartAgent()).To(gm.Succeed(), "failed to restart agent")
		gm.Eventually(func() error {
			_, err := agentSvc.Status()
			return err
		}, 60*time.Second, 1*time.Second).Should(gm.BeNil(), "agent did not become ready after restart")

		// Assert
		result, err := agentSvc.ListApplianceRules()
		gm.Expect(err).ToNot(gm.HaveOccurred())

		var occurrences int
		var again *v2.ApplianceRule
		for i := range result.Rules {
			if result.Rules[i].Name == importedName {
				occurrences++
				again = &result.Rules[i]
			}
		}

		gm.Expect(occurrences).To(gm.Equal(1), "the imported rule was duplicated")
		gm.Expect(again).ToNot(gm.BeNil())
		gm.Expect(again.Id).To(gm.HaveValue(gm.Equal(originalID)), "the upsert changed the rule id")
		gm.Expect(again.Kind).To(gm.Equal(v2.ApplianceRuleKindDefault))
		gm.Expect(again.Conditions).To(gm.HaveLen(1))
	})
})
