package app

import (
	"context"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/compose"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
)

// networkPolicyAdmission returns the pre-write admission check for a project
// candidate. It compiles the effective network policy of every agent exactly as
// the apply report does, so a declaration that cannot layer under the
// daemon-wide policy is refused before the project is persisted.
func networkPolicyAdmission(mediation sandboxEgressMediation, config *appconfig.Config) func(context.Context, *compose.NormalizedProjectSpec) error {
	return func(_ context.Context, spec *compose.NormalizedProjectSpec) error {
		if _, err := agentNetworkPolicyReports(spec, mediation, config); err != nil {
			return apierror.NewNotAppliedFailure(apierror.ReasonNetworkPolicyRejected, err)
		}
		return nil
	}
}
