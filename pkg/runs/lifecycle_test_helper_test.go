package runs

import (
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type testRunLifecycleDeps struct {
	Config           *appconfig.Config
	Store            sandboxes.LifecycleStore
	WorkspaceEnsurer workspaces.WorkspaceEnsurer
	Driver           sandboxes.SandboxDriver
	Executor         sandboxes.AgentEnvironmentPreparer
	Dashboard        DashboardNotifier
	CapTokens        CapabilitySandboxIndexer
	Locks            *sandboxes.LifecycleLocks
	DetachedRuns     sandboxes.DetachedRunReader
}

func newTestRunLifecycle(deps testRunLifecycleDeps) *sandboxes.Lifecycle {
	ensurer := deps.WorkspaceEnsurer
	if ensurer == nil {
		ensurer = &controllerWorkspaceEnsurer{}
	}
	var notifier sandboxes.LifecycleNotifier
	if deps.Dashboard != nil {
		notifier = testRunDashboardNotifier{dashboard: deps.Dashboard}
	}
	return &sandboxes.Lifecycle{
		Config:           deps.Config,
		Store:            deps.Store,
		WorkspaceEnsurer: ensurer,
		Driver:           deps.Driver,
		AccessRevoker:    deps.CapTokens,
		AccessIndexer:    deps.CapTokens,
		Notifier:         notifier,
		AgentPreparer:    deps.Executor,
		Locks:            deps.Locks,
		DetachedRuns:     deps.DetachedRuns,
	}
}

type testRunDashboardNotifier struct {
	dashboard DashboardNotifier
}

func (testRunDashboardNotifier) PublishSandboxUpdated(*domain.SandboxSummary)  {}
func (testRunDashboardNotifier) PublishEventAdded(string, domain.SandboxEvent) {}
func (n testRunDashboardNotifier) NotifyDashboard(reason string) {
	if n.dashboard != nil {
		n.dashboard.Notify(reason)
	}
}
