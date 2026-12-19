package api

import (
	"fmt"
	"slices"
	"strings"

	"github.com/chaitin/agent-compose/pkg/compose"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func OctoBusServerSpecsToProto(values map[string]compose.NormalizedOctoBusServerSpec) []*agentcomposev2.OctoBusServerSpec {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	items := make([]*agentcomposev2.OctoBusServerSpec, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		items = append(items, &agentcomposev2.OctoBusServerSpec{Name: key, Url: value.URL, Token: value.Token})
	}
	return items
}

func octoBusServersFromProto(servers []*agentcomposev2.OctoBusServerSpec) (map[string]compose.OctoBusServerSpec, []*agentcomposev2.ProjectValidationIssue) {
	values := make(map[string]compose.OctoBusServerSpec, len(servers))
	for i, server := range servers {
		name := strings.TrimSpace(server.GetName())
		if name == "" {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("octobus_servers[%d].name", i), "octobus server name is required")}
		}
		if _, ok := values[name]; ok {
			return nil, []*agentcomposev2.ProjectValidationIssue{ProjectValidationIssue(fmt.Sprintf("octobus_servers[%d].name", i), fmt.Sprintf("duplicate octobus server %q", name))}
		}
		values[name] = compose.OctoBusServerSpec{
			URL:   server.GetUrl(),
			Token: server.GetToken(),
		}
	}
	return values, nil
}

func redactOctoBusServerSpecs(values []*agentcomposev2.OctoBusServerSpec) {
	for _, value := range values {
		if value != nil && value.GetToken() != "" {
			value.Token = secretRedactedValue
		}
	}
}
