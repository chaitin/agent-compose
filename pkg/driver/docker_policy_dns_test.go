package driver

import (
	"reflect"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/sandboxinit"
)

func TestDockerSandboxDNSOptionsPinNdotsForPolicyDNS(t *testing.T) {
	tests := []struct {
		name        string
		config      *appconfig.Config
		initEnabled bool
		supervisor  bool
		want        []string
	}{
		{name: "supervisor no-network sandbox", initEnabled: true, supervisor: true, want: []string{"ndots:0"}},
		{name: "default bridge enforce sandbox", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeEnforce)}, initEnabled: true, want: []string{"ndots:0"}},
		{name: "recreated legacy sandbox without init keeps host search order", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeEnforce)}, initEnabled: false},
		{name: "audit mode keeps host search order", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeAudit)}, initEnabled: true},
		{name: "egress off keeps host search order", config: &appconfig.Config{SandboxInitEnabled: true, SandboxInitEgress: string(sandboxinit.EgressModeOff)}, initEnabled: true},
		{name: "no config keeps host search order", config: nil, initEnabled: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := dockerSandboxDNSOptions(test.config, test.initEnabled, test.supervisor); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("dockerSandboxDNSOptions() = %v, want %v", got, test.want)
			}
		})
	}
}
