package capability

import (
	"net/http"
	"strings"

	"github.com/chaitin/agent-compose/pkg/model"
)

// ExtensionHeaders maps validated ingress metadata for both directory reads
// and sandbox RPCs. Keep repeated values in order, including usernames.
func ExtensionHeaders(trusted []model.TrustedHeader) []model.TrustedHeader {
	var out []model.TrustedHeader
	for _, h := range trusted {
		suffix, ok := strings.CutPrefix(strings.ToLower(h.Name), "x-mpi-")
		if !ok || suffix == "" {
			continue
		}
		out = append(out, model.TrustedHeader{Name: ExtensionHeaderPrefix + suffix, Value: h.Value})
	}
	return out
}

func (s Scope) headers() http.Header {
	h := make(http.Header)
	add := func(name, value string) {
		if value != "" && validHeaderFieldValue(value) {
			h.Add(name, value)
		}
	}
	add(ProjectScopeHeader, strings.TrimSpace(s.ProjectID))
	add(ExecutionTypeHeader, s.Execution.Type)
	add(ClientRequestIDHeader, s.Execution.ClientRequestID)
	for _, ext := range ExtensionHeaders(s.TrustedHeaders) {
		add(ext.Name, ext.Value)
	}
	if h.Get(ExtUsernameHeader) == "" {
		add(ExtUsernameHeader, strings.TrimSpace(s.Username))
	}
	return h
}
