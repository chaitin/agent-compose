package config

import "testing"

func TestIntegrationEgressUDPConfigWorkflows(t *testing.T) {
	t.Run("env var names", TestEgressUDPEnvVarNames)
	t.Run("defaults", TestEgressUDPDefaults)
	t.Run("environment overrides", TestEgressUDPParsesEnvironmentOverrides)
	t.Run("invalid values keep defaults", TestEgressUDPRejectsInvalidValuesByKeepingDefaults)
}

func TestE2EEgressUDPConfigWorkflows(t *testing.T) {
	TestIntegrationEgressUDPConfigWorkflows(t)
}
