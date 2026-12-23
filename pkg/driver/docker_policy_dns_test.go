package driver

import (
	"reflect"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/sandboxinit"
)

func TestDockerSandboxDNSOptionsPinNdotsForPolicyDNS(t *testing.T) {
	tests := []struct {
		name       string
		config     *appconfig.Config
		supervisor bool
		want       []string
	}{
		{name: "supervisor no-network sandbox", supervisor: true, want: []string{"ndots:0"}},
		{name: "default bridge enforce sandbox", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeEnforce)}, want: []string{"ndots:0"}},
		{name: "audit mode keeps host search order", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeAudit)}},
		{name: "egress off keeps host search order", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeOff)}},
		{name: "no config keeps host search order", config: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := dockerSandboxDNSOptions(test.config, test.supervisor); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("dockerSandboxDNSOptions() = %v, want %v", got, test.want)
			}
		})
	}
}
