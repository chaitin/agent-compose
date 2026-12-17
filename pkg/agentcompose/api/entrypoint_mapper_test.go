package api

import (
	"context"
	"reflect"
	"testing"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/compose"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func TestEntrypointProtoAndYAMLShapeRoundTrip(t *testing.T) {
	src := &compose.EntrypointSpec{
		Command: []string{"node", "/opt/agent/router.mjs", "--strict"},
		Cwd:     "/opt/agent",
	}
	protoSpec := EntrypointSpecToProto(src)
	if protoSpec == nil {
		t.Fatal("EntrypointSpecToProto() returned nil")
	}
	if !reflect.DeepEqual(protoSpec.GetCommand(), src.Command) {
		t.Fatalf("proto command = %v, want %v", protoSpec.GetCommand(), src.Command)
	}
	if protoSpec.GetCwd() != src.Cwd {
		t.Fatalf("proto cwd = %q, want %q", protoSpec.GetCwd(), src.Cwd)
	}

	if EntrypointSpecToProto(nil) != nil {
		t.Fatal("EntrypointSpecToProto(nil) != nil")
	}

	agentProto := &agentcomposev2.AgentSpec{
		Name:       "router",
		Provider:   "codex",
		Entrypoint: protoSpec,
	}
	agents, issues := AgentYAMLMap([]*agentcomposev2.AgentSpec{agentProto})
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	yamlMap := agents["router"].(map[string]any)
	rawEntrypoint, ok := yamlMap["entrypoint"].(map[string]any)
	if !ok {
		t.Fatalf("yamlMap[entrypoint] = %#v, want map[string]any", yamlMap["entrypoint"])
	}
	if !reflect.DeepEqual(rawEntrypoint["command"], src.Command) {
		t.Fatalf("yaml entrypoint.command = %#v, want %v", rawEntrypoint["command"], src.Command)
	}
	if rawEntrypoint["cwd"] != src.Cwd {
		t.Fatalf("yaml entrypoint.cwd = %#v, want %q", rawEntrypoint["cwd"], src.Cwd)
	}
}

func TestEmptyEntrypointIsNotDropped(t *testing.T) {
	agents, issues := AgentYAMLMap([]*agentcomposev2.AgentSpec{{Name: "router", Entrypoint: &agentcomposev2.EntrypointSpec{}}})
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	if _, ok := agents["router"].(map[string]any)["entrypoint"]; !ok {
		t.Fatal("empty entrypoint must reach compose validation")
	}
}

func TestEngineCapabilitiesReportsAgentEntrypoint(t *testing.T) {
	handler := NewEngineCapabilitiesV2Handler(testEngineSnapshot(t), nil)
	resp, err := handler.GetCapabilities(context.Background(), connect.NewRequest(&agentcomposev2.GetEngineCapabilitiesRequest{}))
	if err != nil {
		t.Fatalf("GetCapabilities() error = %v", err)
	}
	if !resp.Msg.GetAgentEntrypoint() {
		t.Fatal("GetAgentEntrypoint() = false, want true")
	}
}
