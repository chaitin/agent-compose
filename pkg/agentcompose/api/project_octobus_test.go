package api

import (
	"testing"

	"github.com/chaitin/agent-compose/pkg/compose"
)

func TestProjectSpecOctoBusServersRoundTripAndRedaction(t *testing.T) {
	spec := &compose.NormalizedProjectSpec{
		Name: "octobus",
		Variables: map[string]compose.EnvVarSpec{
			"A_PROJECT_SECRET": {Value: "project-secret", Secret: true},
			"Z_PROJECT_PUBLIC": {Value: "project-public"},
		},
		MCPServers: map[string]compose.NormalizedMCPServerSpec{
			"project-mcp": {
				Env:     map[string]compose.EnvVarSpec{"TOKEN": {Value: "project-mcp-env", Secret: true}},
				Headers: map[string]compose.EnvVarSpec{"Authorization": {Value: "project-mcp-header", Secret: true}},
			},
		},
		OctoBusServers: map[string]compose.NormalizedOctoBusServerSpec{
			"public":   {URL: "https://public.example"},
			"internal": {URL: "https://internal.example", Token: "secret-token"},
		},
		Workspaces: map[string]compose.WorkspaceSpec{
			"private": {Provider: "git", URL: "https://example.test/repo.git", Username: "git-user", Password: "git-password"},
		},
		Agents: []compose.NormalizedAgentSpec{{
			Name: "worker",
			Env:  map[string]compose.EnvVarSpec{"TOKEN": {Value: "agent-secret", Secret: true}},
			MCPServers: map[string]compose.NormalizedMCPServerSpec{
				"agent-mcp": {
					Env:     map[string]compose.EnvVarSpec{"TOKEN": {Value: "agent-mcp-env", Secret: true}},
					Headers: map[string]compose.EnvVarSpec{"Authorization": {Value: "agent-mcp-header", Secret: true}},
				},
			},
			Workspace: &compose.WorkspaceSpec{Provider: "git", URL: "https://example.test/agent.git", Token: "git-token"},
		}},
	}

	wire := ProjectSpecToProto(spec)
	if len(wire.GetOctobusServers()) != 2 || wire.GetOctobusServers()[0].GetName() != "internal" || wire.GetOctobusServers()[0].GetToken() != "secret-token" {
		t.Fatalf("octobus proto = %#v", wire.GetOctobusServers())
	}
	parsed, issues := ProjectSpecFromProto(wire)
	if len(issues) != 0 {
		t.Fatalf("ProjectSpecFromProto issues = %#v", issues)
	}
	if len(parsed.OctoBusServers) != 2 {
		t.Fatalf("octobus servers = %#v", parsed.OctoBusServers)
	}
	internal, ok := parsed.OctoBusServers["internal"]
	if !ok || internal.URL != "https://internal.example" || internal.Token != "secret-token" {
		t.Fatalf("internal octobus server = %#v", parsed.OctoBusServers["internal"])
	}

	redacted := ProjectSpecToProtoRedacted(spec)
	if got := redacted.GetOctobusServers()[0].GetToken(); got == "secret-token" || got == "" {
		t.Fatalf("redacted token = %q", got)
	}
	if got := redacted.GetVariables()[0].GetValue(); got != secretRedactedValue {
		t.Fatalf("redacted project variable = %q", got)
	}
	if got := redacted.GetVariables()[1].GetValue(); got != "project-public" {
		t.Fatalf("non-secret project variable = %q", got)
	}
	if got := redacted.GetMcpServers()[0].GetEnv()[0].GetValue(); got != secretRedactedValue {
		t.Fatalf("redacted project MCP env = %q", got)
	}
	if got := redacted.GetMcpServers()[0].GetHeaders()[0].GetValue(); got != secretRedactedValue {
		t.Fatalf("redacted project MCP header = %q", got)
	}
	if got := redacted.GetAgents()[0].GetEnv()[0].GetValue(); got != secretRedactedValue {
		t.Fatalf("redacted agent env = %q", got)
	}
	if got := redacted.GetAgents()[0].GetMcpServers()[0].GetEnv()[0].GetValue(); got != secretRedactedValue {
		t.Fatalf("redacted agent MCP env = %q", got)
	}
	if got := redacted.GetAgents()[0].GetMcpServers()[0].GetHeaders()[0].GetValue(); got != secretRedactedValue {
		t.Fatalf("redacted agent MCP header = %q", got)
	}
	if workspace := redacted.GetWorkspaces()[0].GetWorkspace(); workspace.GetUsername() != secretRedactedValue || workspace.GetPassword() != secretRedactedValue {
		t.Fatalf("redacted project workspace = %#v", workspace)
	}
	if got := redacted.GetAgents()[0].GetWorkspace().GetToken(); got != secretRedactedValue {
		t.Fatalf("redacted agent workspace token = %q", got)
	}
	if got := wire.GetOctobusServers()[0].GetToken(); got != "secret-token" {
		t.Fatalf("redaction mutated source token = %q", got)
	}
	if got := wire.GetVariables()[0].GetValue(); got != "project-secret" {
		t.Fatalf("redaction mutated source project variable = %q", got)
	}
	if got := wire.GetMcpServers()[0].GetHeaders()[0].GetValue(); got != "project-mcp-header" {
		t.Fatalf("redaction mutated source MCP header = %q", got)
	}
	if got := wire.GetAgents()[0].GetMcpServers()[0].GetEnv()[0].GetValue(); got != "agent-mcp-env" {
		t.Fatalf("redaction mutated source agent MCP env = %q", got)
	}
	if got := wire.GetWorkspaces()[0].GetWorkspace().GetPassword(); got != "git-password" {
		t.Fatalf("redaction mutated source workspace password = %q", got)
	}
}
