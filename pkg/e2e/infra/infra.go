package infra

import "github.com/kubev2v/assisted-migration-agent/pkg/e2e/vcsim"

// InfraManager abstracts infrastructure lifecycle for e2e tests.
// Container-based: starts/stops containers via Podman.
// VM-based: no-op, infrastructure is managed externally (kind + deploy/e2e.mk).
type InfraManager interface {
	StartOIDC(addr string) error
	StopOIDC() error
	GenerateToken(username, orgID, email string) (string, error)
	StartPostgres() error
	StopPostgres() error
	StartBackend() error
	StopBackend() error
	StartVcsim() error
	StopVcsim() error
	AddVMs(vms []vcsim.VM) ([]vcsim.VM, error)
	RemoveVM(name string) error
	StartAgent(cfg AgentConfig) (string, error)
	StopAgent() error
	RestartAgent() error
	RemoveAgent() error
}

// AgentConfig holds configuration for starting an agent instance.
type AgentConfig struct {
	AgentID        string
	SourceID       string
	Mode           string // "connected" or "disconnected"
	ConsoleURL     string
	UpdateInterval string // e.g. "1s"
	ISOPath        string // Path to the bootable ISO on disk (VM mode: booted via libvirt)
	APIVersion     string
	Version        string // Optional override for the running appliance version.

	// ApplianceRulesFile is a host path to a JSON file with appliance rule
	// definitions. Container mode mounts it read-only and exposes it through
	// AGENT_APPLIANCE_RULES so the agent imports the rules on startup.
	ApplianceRulesFile string
}

const (
	VcsimUsername = "core"
	VcsimPassword = "123456"
	VcsimURL      = "https://localhost:8989/sdk"
)
