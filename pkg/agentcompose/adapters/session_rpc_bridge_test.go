package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/capabilities"
	"github.com/chaitin/agent-compose/pkg/capability"
	appconfig "github.com/chaitin/agent-compose/pkg/config"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	"github.com/chaitin/agent-compose/pkg/execution"
	"github.com/chaitin/agent-compose/pkg/internal/testutil"
	"github.com/chaitin/agent-compose/pkg/llms"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
	"github.com/chaitin/agent-compose/pkg/schedulers"
	"github.com/chaitin/agent-compose/pkg/workspaces"
)

type fakeRPCSandboxDriver struct {
	startCalls    []string
	startSessions []*domain.Sandbox
	onStart       func(*domain.Sandbox)
	stopCalls     []string
	releaseCalls  []string
	validateErr   error
	startErr      error
	stopErr       error
	releaseErr    error
}

type cancellationAwareRPCSandboxDriver struct {
	*fakeRPCSandboxDriver
	preparationStarted chan struct{}
}

func (d *cancellationAwareRPCSandboxDriver) PrepareSandboxStop(ctx context.Context, _ *domain.Sandbox, _ domain.VMState, _ time.Duration) (sandboxes.StopPreparationResult, error) {
	close(d.preparationStarted)
	<-ctx.Done()
	return sandboxes.StopPreparationResult{}, ctx.Err()
}

func (d *fakeRPCSandboxDriver) ValidateSandboxRuntime(*domain.Sandbox) error {
	return d.validateErr
}

func (d *fakeRPCSandboxDriver) StartSandboxVM(_ context.Context, session *domain.Sandbox) error {
	d.startCalls = append(d.startCalls, session.Summary.ID)
	d.startSessions = append(d.startSessions, session)
	if d.onStart != nil {
		d.onStart(session)
	}
	return d.startErr
}

func (d *fakeRPCSandboxDriver) StopSandboxVM(_ context.Context, session *domain.Sandbox) error {
	d.stopCalls = append(d.stopCalls, session.Summary.ID)
	return d.stopErr
}

func (d *fakeRPCSandboxDriver) ReleaseSandboxRuntime(_ context.Context, session *domain.Sandbox) error {
	d.releaseCalls = append(d.releaseCalls, session.Summary.ID)
	return d.releaseErr
}

type testCapabilityProvider struct {
	target string
	guide  func(context.Context, string) ([]byte, error)
}

type scopedTestCapabilityProvider struct {
	testCapabilityProvider
	guideForScope func(context.Context, capabilities.GuideScope, string) ([]byte, error)
}

func (p scopedTestCapabilityProvider) CapabilityGuideForScope(ctx context.Context, scope capabilities.GuideScope, declaration string) ([]byte, error) {
	return p.guideForScope(ctx, scope, declaration)
}

func (p testCapabilityProvider) Status(context.Context) capability.Status {
	return capability.Status{Configured: true, OK: true, Status: "ok"}
}

func (p testCapabilityProvider) ListCapsets(context.Context) ([]capability.Capset, error) {
	return nil, nil
}

func (p testCapabilityProvider) Catalog(context.Context, string) (capability.Catalog, error) {
	return capability.Catalog{}, nil
}

func (p testCapabilityProvider) CapabilityGuide(ctx context.Context, capsetID string) ([]byte, error) {
	if p.guide == nil {
		return nil, capability.ErrNotConfigured
	}
	return p.guide(ctx, capsetID)
}

func (p testCapabilityProvider) ProxyTarget() string {
	return p.target
}

func TestSandboxRPCBridgeCallJSONSupportsSandboxRPCs(t *testing.T) {
	ctx := schedulers.WithSandboxCreationContext(t.Context(), schedulers.SandboxCreationContext{ProjectID: "project-1"})
	bridge, driver := newTestSandboxRPCBridge(t)

	createJSON, err := callSandboxRPC(ctx, bridge, "CreateSandbox", `{"title":"Scheduler Created","tags":[{"name":"origin","value":"test"}]}`)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	var created sandboxRPCResponse
	if err := json.Unmarshal([]byte(createJSON), &created); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	sandboxID := created.Sandbox.Summary.SandboxID
	if sandboxID == "" {
		t.Fatalf("expected CreateSandbox to return a sandbox id")
	}
	if got, want := created.Sandbox.Summary.VMStatus, domain.VMStatusRunning; got != want {
		t.Fatalf("CreateSandbox vm status = %q, want %q", got, want)
	}
	if len(driver.startCalls) != 1 {
		t.Fatalf("StartSandboxVM call count = %d, want 1", len(driver.startCalls))
	}

	getJSON, err := callSandboxRPC(ctx, bridge, "GetSandbox", `{"sandboxId":"`+sandboxID+`"}`)
	if err != nil {
		t.Fatalf("GetSandbox returned error: %v", err)
	}
	var gotSession sandboxRPCResponse
	if err := json.Unmarshal([]byte(getJSON), &gotSession); err != nil {
		t.Fatalf("unmarshal get response: %v", err)
	}
	if gotSession.Sandbox.Summary.SandboxID != sandboxID {
		t.Fatalf("GetSandbox sandbox id = %q, want %q", gotSession.Sandbox.Summary.SandboxID, sandboxID)
	}

	listJSON, err := callSandboxRPC(ctx, bridge, "ListSandboxes", `{"vmStatus":" running "}`)
	if err != nil {
		t.Fatalf("ListSandboxes returned error: %v", err)
	}
	var listed sandboxRPCListResponse
	if err := json.Unmarshal([]byte(listJSON), &listed); err != nil {
		t.Fatalf("unmarshal list response: %v", err)
	}
	if len(listed.Sandboxes) != 1 || listed.Sandboxes[0].SandboxID != sandboxID {
		t.Fatalf("listed sandboxes = %#v, want one sandbox %s", listed.Sandboxes, sandboxID)
	}
	if _, err := callSandboxRPC(ctx, bridge, "ListSandboxes", `{"vmStatus":"definitely-invalid"}`); !errors.Is(err, domain.ErrInvalidArgument) || !strings.Contains(err.Error(), `invalid sandbox status "definitely-invalid"`) {
		t.Fatalf("ListSandboxes invalid vmStatus error = %v", err)
	}

	if _, err := callSandboxRPC(ctx, bridge, "GetSandboxProxy", `{"sandboxId":"`+sandboxID+`"}`); err == nil || !strings.Contains(err.Error(), "jupyter is not enabled") {
		t.Fatalf("GetSandboxProxy error = %v, want jupyter disabled error", err)
	}

	stopJSON, err := callSandboxRPC(ctx, bridge, "StopSandbox", `{"sandboxId":"`+sandboxID+`"}`)
	if err != nil {
		t.Fatalf("StopSandbox returned error: %v", err)
	}
	var stopped sandboxRPCResponse
	if err := json.Unmarshal([]byte(stopJSON), &stopped); err != nil {
		t.Fatalf("unmarshal stop response: %v", err)
	}
	if got, want := stopped.Sandbox.Summary.VMStatus, domain.VMStatusStopped; got != want {
		t.Fatalf("StopSandbox vm status = %q, want %q", got, want)
	}
	if len(driver.stopCalls) != 1 {
		t.Fatalf("StopSandboxVM call count = %d, want 1", len(driver.stopCalls))
	}

	resumeJSON, err := callSandboxRPC(ctx, bridge, "ResumeSandbox", `{"sandboxId":"`+sandboxID+`"}`)
	if err != nil {
		t.Fatalf("ResumeSandbox returned error: %v", err)
	}
	var resumed sandboxRPCResponse
	if err := json.Unmarshal([]byte(resumeJSON), &resumed); err != nil {
		t.Fatalf("unmarshal resume response: %v", err)
	}
	if got, want := resumed.Sandbox.Summary.VMStatus, domain.VMStatusRunning; got != want {
		t.Fatalf("ResumeSandbox vm status = %q, want %q", got, want)
	}
	if len(driver.startCalls) != 2 {
		t.Fatalf("StartSandboxVM call count after resume = %d, want 2", len(driver.startCalls))
	}

	if _, err := callSandboxRPC(ctx, bridge, "MissingRPC", `{}`); err == nil || !strings.Contains(err.Error(), "unsupported sandbox rpc") {
		t.Fatalf("unsupported rpc error = %v", err)
	}
	if _, err := callSandboxRPC(ctx, bridge, "GetSandbox", `{bad json`); err == nil || !strings.Contains(err.Error(), "decode sandbox rpc request") {
		t.Fatalf("bad json error = %v", err)
	}
}

func TestIntegrationSandboxRPCBridgeSchedulerResumeChecksProject(t *testing.T) {
	for _, tc := range []struct {
		name, schedulerProject, sandboxProject, requestID string
		allow                                             bool
	}{
		{name: "cross project without request ID", schedulerProject: "a", sandboxProject: "b"},
		{name: "cross project with discarded request ID", schedulerProject: "a", sandboxProject: "b", requestID: strings.Repeat("x", 257)},
		{name: "cross project with request ID", schedulerProject: "a", sandboxProject: "b", requestID: "run-1"},
		{name: "missing scheduler project", sandboxProject: "b"},
		{name: "missing sandbox project", schedulerProject: "a"},
		{name: "both projects missing"},
		{name: "same project without request ID", schedulerProject: "a", sandboxProject: "a", allow: true},
		{name: "same project with request ID", schedulerProject: "a", sandboxProject: "a", requestID: "run-1", allow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			bridge, driver := newTestSandboxRPCBridge(t)
			const token = "resume-test-token"
			sandbox, err := bridge.store.CreateSandbox(ctx, "resume", "", bridge.config.RuntimeDriver, bridge.config.DefaultImage, "", domain.SandboxTypeManual, nil,
				[]domain.SandboxEnvVar{{Name: capabilities.SandboxTokenEnvName, Value: token, Secret: true}},
				[]domain.SandboxTag{{Name: capabilities.CapsetTagName, Value: "dev"}, {Name: "project", Value: tc.sandboxProject}},
			)
			if err != nil {
				t.Fatal(err)
			}
			sandbox.Summary.VMStatus = domain.VMStatusStopped
			if err := bridge.store.UpdateSandbox(ctx, sandbox); err != nil {
				t.Fatal(err)
			}
			resolver := NewCapabilitySandboxResolver(bridge.store)
			if err := resolver.Rebuild(ctx); err != nil {
				t.Fatal(err)
			}
			bridge.lifecycle.AccessIndexer = resolver
			bridge.lifecycle.AccessRevoker = resolver
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reads.Add(1)
				_, _ = w.Write([]byte(`{"capset_id":"dev"}`))
			}))
			defer server.Close()
			bridge.cap = capabilities.NewDynamicProvider(staticGatewaySource{addr: server.URL}, "agent-compose:9100")

			ctx = domain.NewContextWithTrustedHeaders(ctx, []domain.TrustedHeader{{Name: "x-mpi-user-id", Value: "user-1"}})
			ctx = domain.WithRootExecution(ctx, domain.ExecutionScheduler, tc.requestID)
			ctx = schedulers.WithSandboxCreationContext(ctx, schedulers.SandboxCreationContext{ProjectID: tc.schedulerProject})
			_, err = bridge.CallJSONWithSource(ctx, "ResumeSandbox", `{"sandboxId":"`+sandbox.Summary.ID+`"}`, domain.SandboxTypeScript+":scheduler-1")
			binding, resolveErr := resolver.ResolveCapabilitySandbox(ctx, token)
			if tc.allow {
				if err != nil || reads.Load() != 2 || len(driver.startCalls) != 1 {
					t.Fatalf("same-project resume: err=%v, directory reads=%d, starts=%d", err, reads.Load(), len(driver.startCalls))
				}
				if resolveErr != nil || binding.ProjectID != tc.schedulerProject || binding.Execution != (domain.RootExecution{}) || len(binding.TrustedHeaders) != 0 {
					t.Fatalf("incorrect project or execution binding after resume: %v", resolveErr)
				}
				return
			}
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("resume error = %v, want permission denied", err)
			}
			if reads.Load() != 0 || len(driver.startCalls) != 0 || !errors.Is(resolveErr, domain.ErrNotFound) {
				t.Errorf("denied resume: directory reads=%d, starts=%d, binding err=%v", reads.Load(), len(driver.startCalls), resolveErr)
			}
		})
	}
}

func TestSandboxRPCBridgeGracefulStopPreservesRequestCancellation(t *testing.T) {
	bridge, baseDriver := newTestSandboxRPCBridge(t)
	sandbox, err := bridge.createSandbox(context.Background(), sandboxRPCCreateRequest{Title: "cancel graceful stop"}, domain.SandboxTypeManual)
	if err != nil {
		t.Fatalf("createSandbox() error = %v", err)
	}
	driver := &cancellationAwareRPCSandboxDriver{
		fakeRPCSandboxDriver: baseDriver,
		preparationStarted:   make(chan struct{}),
	}
	bridge.lifecycle.Driver = driver
	ctx, cancel := context.WithCancel(context.Background())
	resultCh := make(chan error, 1)
	go func() {
		_, stopErr := bridge.StopSandboxWithOptions(ctx, sandbox.Summary.ID, sandboxes.StopOptions{Mode: sandboxes.StopModeGraceful, GracePeriod: time.Hour})
		resultCh <- stopErr
	}()
	<-driver.preparationStarted
	cancel()

	select {
	case stopErr := <-resultCh:
		if !errors.Is(stopErr, context.Canceled) && connect.CodeOf(stopErr) != connect.CodeCanceled {
			t.Fatalf("StopSandboxWithOptions() error = %v, want request cancellation", stopErr)
		}
	case <-time.After(time.Second):
		t.Fatal("StopSandboxWithOptions() ignored request cancellation")
	}
}

func TestSandboxRPCBridgeCreateSandboxInheritsSchedulerAgentEnvironment(t *testing.T) {
	ctx := context.Background()
	bridge, driver := newTestSandboxRPCBridge(t)
	bridge.config.RuntimeBaseURL = "http://agent-compose.test:7410"
	definition := createNativeTestAgent(t, ctx, bridge.configDB, domain.AgentDefinition{
		ID:           "agent-scheduler",
		Name:         "scheduler-agent",
		Enabled:      true,
		Provider:     "codex",
		Model:        "gpt-scheduler",
		SystemPrompt: "Scheduler inherited prompt",
		EnvItems:     []domain.SandboxEnvVar{{Name: "AGENT_ENV", Value: "from-agent"}},
	})
	ctx = schedulers.WithSandboxCreationContext(ctx, schedulers.SandboxCreationContext{
		ProjectID:         "own-project",
		AgentDefinitionID: definition.ID,
		Provider:          "claude",
	})
	ctx = domain.WithRootExecution(ctx, domain.ExecutionScheduler, "run-id")
	responseJSON, err := bridge.CallJSONWithSource(ctx, "CreateSandbox", `{"title":"scheduler child","tags":[{"name":"project","value":"other"}],"envItems":[{"name":"REQUEST_ENV","value":"from-script"}]}`, domain.SandboxTypeScript+":scheduler-1")
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	var response sandboxRPCResponse
	if err := json.Unmarshal([]byte(responseJSON), &response); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	loaded, err := bridge.store.GetSandbox(ctx, response.Sandbox.Summary.SandboxID)
	if err != nil {
		t.Fatalf("GetSandbox returned error: %v", err)
	}
	if got := capabilities.GuideScopeFromSandbox(loaded).ProjectID; got != "own-project" {
		t.Fatalf("unexpected callback project: %q", got)
	}
	other := schedulers.WithSandboxCreationContext(ctx, schedulers.SandboxCreationContext{ProjectID: "other"})
	if _, err := bridge.resumeSandbox(other, loaded.Summary.ID, domain.SandboxTypeScript+":scheduler-2"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-project resume: %v", err)
	}
	env := domain.SandboxEnvMap(loaded.EnvItems)
	if env["AGENT_ENV"] != "from-agent" || env["REQUEST_ENV"] != "from-script" {
		t.Fatalf("sandbox env = %#v", env)
	}
	if execution.SessionTagValue(loaded.Summary.Tags, domain.AgentSandboxTagID) != definition.ID {
		t.Fatalf("sandbox tags = %#v", loaded.Summary.Tags)
	}
	if execution.SessionTagValue(loaded.Summary.Tags, domain.AgentSandboxTagProvider) != definition.Provider {
		t.Fatalf("sandbox provider tag = %#v", loaded.Summary.Tags)
	}
	if data, err := os.ReadFile(execution.HostAgentSystemPromptPath(loaded)); err != nil || string(data) != definition.SystemPrompt {
		t.Fatalf("system prompt = %q err=%v", string(data), err)
	}
	if len(driver.startSessions) != 1 {
		t.Fatalf("driver start sessions = %d", len(driver.startSessions))
	}
}

func TestSandboxRPCBridgeCreateSandboxInheritsStoppedRuntimePolicy(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)
	definition := createNativeTestAgent(t, ctx, bridge.configDB, domain.AgentDefinition{
		ID:         "agent-scheduler-remove-runtime",
		Name:       "scheduler-agent-remove-runtime",
		Enabled:    true,
		ConfigJSON: `{"policy":{"stopped_runtime_policy":"remove"}}`,
	})
	ctx = schedulers.WithSandboxCreationContext(ctx, schedulers.SandboxCreationContext{
		AgentDefinitionID: definition.ID,
	})

	responseJSON, err := bridge.CallJSONWithSource(ctx, "CreateSandbox", `{"title":"scheduler child"}`, domain.SandboxTypeScript+":scheduler-1")
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	var response sandboxRPCResponse
	if err := json.Unmarshal([]byte(responseJSON), &response); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	loaded, err := bridge.store.GetSandbox(ctx, response.Sandbox.Summary.SandboxID)
	if err != nil {
		t.Fatalf("GetSandbox returned error: %v", err)
	}
	if got, want := loaded.StoppedRuntimePolicy, domain.StoppedRuntimePolicyRemove; got != want {
		t.Fatalf("stopped runtime policy = %q, want %q", got, want)
	}
}

func TestSandboxRPCBridgeRuntimeReleaseFailureRevokesCapabilityAfterConfirmedStop(t *testing.T) {
	ctx := context.Background()
	bridge, driver := newTestSandboxRPCBridge(t)
	releaseErr := errors.New("runtime release failed")
	driver.releaseErr = releaseErr
	resolver := NewCapabilitySandboxResolver(bridge.store)
	resolver.initialized = true
	bridge.lifecycle.AccessIndexer = resolver
	bridge.lifecycle.AccessRevoker = resolver

	const capabilityToken = "rpc-capability-token"
	sandbox, err := bridge.store.CreateSandbox(ctx, "release failure", "", driverpkg.RuntimeDriverBoxlite, "", "", domain.SandboxTypeManual, nil,
		[]domain.SandboxEnvVar{{Name: capabilities.SandboxTokenEnvName, Value: capabilityToken, Secret: true}},
		[]domain.SandboxTag{{Name: capabilities.CapsetTagName, Value: "dev"}},
	)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	sandbox.Summary.VMStatus = domain.VMStatusRunning
	sandbox.StoppedRuntimePolicy = domain.StoppedRuntimePolicyRemove
	if err := bridge.store.UpdateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	resolver.IndexSandbox(context.Background(), sandbox)
	if _, ok := resolver.tokens[capabilityToken]; !ok {
		t.Fatal("capability token was not indexed before stop")
	}

	if _, err := bridge.StopSandbox(ctx, sandbox.Summary.ID); err == nil || !strings.Contains(err.Error(), releaseErr.Error()) {
		t.Fatalf("StopSandbox error = %v, want release failure", err)
	}
	if _, ok := resolver.tokens[capabilityToken]; ok {
		t.Fatal("capability token remains indexed after confirmed stop")
	}
	loaded, err := bridge.store.GetSandbox(ctx, sandbox.Summary.ID)
	if err != nil {
		t.Fatalf("GetSandbox returned error: %v", err)
	}
	if loaded.Summary.VMStatus != domain.VMStatusStopped || sandboxes.EffectiveStoppedRuntimeState(loaded) != domain.StoppedRuntimeStateReleasePending {
		t.Fatalf("stopped sandbox = %#v release=%#v", loaded.Summary, loaded.StoppedRuntime)
	}
}

func TestSandboxRPCBridgeCreateIgnoresRequestedAgentIdentityTags(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)

	loaded, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{
		Title: "untrusted agent tags",
		Tags: []domain.SandboxTag{
			{Name: domain.AgentSandboxTagID, Value: "forged-agent"},
			{Name: domain.AgentSandboxTagName, Value: "forged-name"},
			{Name: domain.AgentSandboxTagProvider, Value: "claude"},
			{Name: "custom", Value: "preserved"},
		},
	}, domain.SandboxTypeManual)
	if err != nil {
		t.Fatalf("createSandbox returned error: %v", err)
	}
	if execution.SessionTagValue(loaded.Summary.Tags, domain.AgentSandboxTagID) != "" || execution.SessionTagValue(loaded.Summary.Tags, domain.AgentSandboxTagName) != "" {
		t.Fatalf("sandbox retained requested agent identity: %#v", loaded.Summary.Tags)
	}
	if execution.SessionTagValue(loaded.Summary.Tags, domain.AgentSandboxTagProvider) != domain.DefaultAgentProvider || execution.SessionTagValue(loaded.Summary.Tags, "custom") != "preserved" {
		t.Fatalf("sandbox tags = %#v", loaded.Summary.Tags)
	}
}

func TestSandboxRPCBridgeCapabilityGuideLifecycle(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)
	catalog := "# Catalog: dev\n\ninitial"
	bridge.cap = testCapabilityProvider{
		target: "agent-compose:9100",
		guide: func(context.Context, string) ([]byte, error) {
			return []byte(catalog), nil
		},
	}
	capTokens := NewCapabilitySandboxResolver(bridge.store)
	bridge.lifecycle.AccessIndexer = capTokens
	bridge.lifecycle.AccessRevoker = capTokens

	sandbox, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{Title: "capability", CapsetIDs: []string{"dev"}}, domain.SandboxTypeManual)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, item := range sandbox.EnvItems {
		env[item.Name] = item.Value
	}
	if env[capabilities.ProxyTargetEnvName] != "agent-compose:9100" || env[capabilities.SandboxTokenEnvName] == "" {
		t.Fatalf("capability gateway vars not injected: %+v", env)
	}
	sessionID := sandbox.Summary.ID
	session, err := bridge.store.GetSandbox(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	capabilityToken := capabilities.SandboxToken(session)
	binding, err := capTokens.ResolveCapabilitySandbox(ctx, capabilityToken)
	if err != nil || binding.SandboxID != sessionID || len(binding.CapsetIDs) != 1 || binding.CapsetIDs[0] != "dev" {
		t.Fatalf("capability token binding = %#v err=%v", binding, err)
	}
	if capsets := capabilities.SandboxCapsets(session); len(capsets) != 1 || capsets[0] != "dev" {
		t.Fatalf("capset tag not injected: %+v", capsets)
	}
	if _, err := os.Stat(filepath.Join(session.Summary.WorkspacePath, "CAPABILITIES.md")); !os.IsNotExist(err) {
		t.Fatalf("capability guide must not be written into workspace, stat err = %v", err)
	}
	guidePath := capabilities.SandboxGuidePath(session)
	guide, err := os.ReadFile(guidePath)
	if err != nil {
		t.Fatalf("capability guide not written: %v", err)
	}
	if !strings.Contains(string(guide), capabilities.ProxyTargetEnvName) || !strings.Contains(string(guide), "initial") {
		t.Fatalf("capability guide content = %s", guide)
	}

	if err := os.Remove(guidePath); err != nil {
		t.Fatalf("remove capability guide: %v", err)
	}
	catalog = "# Catalog: dev\n\nrefreshed"
	if _, err := bridge.StopSandbox(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := capTokens.ResolveCapabilitySandbox(ctx, capabilityToken); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("stopped sandbox token resolve error = %v", err)
	}
	if _, err := bridge.ResumeSandbox(ctx, sessionID); err != nil {
		t.Fatal(err)
	}
	if binding, err := capTokens.ResolveCapabilitySandbox(ctx, capabilityToken); err != nil || binding.SandboxID != sessionID {
		t.Fatalf("resumed sandbox token binding = %#v err=%v", binding, err)
	}
	guide, err = os.ReadFile(guidePath)
	if err != nil {
		t.Fatalf("capability guide not refreshed: %v", err)
	}
	if !strings.Contains(string(guide), "refreshed") {
		t.Fatalf("capability guide content was not refreshed: %s", guide)
	}
}

func TestSandboxRPCBridgeHistoricalUnsupportedRuntimeIsUnimplementedAndPreservesSummary(t *testing.T) {
	ctx := context.Background()
	bridge, driver := newTestSandboxRPCBridge(t)
	unsupported := domain.ClassifyError(domain.ErrUnsupported, "", driverpkg.ErrRuntimeDriverNotCompiled)
	session, err := bridge.store.CreateSandbox(ctx, "historical", "", driverpkg.RuntimeDriverMicrosandbox, "guest:latest", "", domain.SandboxTypeManual, nil, nil, nil)
	if err != nil {
		t.Fatalf("CreateSandbox returned error: %v", err)
	}
	session.Summary.VMStatus = domain.VMStatusStopped
	session.Summary.RuntimeRef = "original-runtime-ref"
	if err := bridge.store.UpdateSandbox(ctx, session); err != nil {
		t.Fatalf("UpdateSandbox returned error: %v", err)
	}
	driver.validateErr = unsupported

	_, err = bridge.ResumeSandbox(ctx, session.Summary.ID)
	if connect.CodeOf(err) != connect.CodeUnimplemented || !errors.Is(err, driverpkg.ErrRuntimeDriverNotCompiled) {
		t.Fatalf("ResumeSandbox error = %v, code=%v; want unimplemented typed error", err, connect.CodeOf(err))
	}
	loaded, err := bridge.store.GetSandbox(ctx, session.Summary.ID)
	if err != nil {
		t.Fatalf("GetSandbox after resume returned error: %v", err)
	}
	if loaded.Summary.VMStatus != domain.VMStatusStopped || loaded.Summary.Driver != driverpkg.RuntimeDriverMicrosandbox || loaded.Summary.RuntimeRef != "original-runtime-ref" {
		t.Fatalf("unsupported resume changed summary: %#v", loaded.Summary)
	}

	driver.validateErr = nil
	driver.stopErr = unsupported
	loaded.Summary.VMStatus = domain.VMStatusRunning
	if err := bridge.store.UpdateSandbox(ctx, loaded); err != nil {
		t.Fatalf("UpdateSandbox running returned error: %v", err)
	}
	_, err = bridge.StopSandbox(ctx, session.Summary.ID)
	if connect.CodeOf(err) != connect.CodeUnimplemented || !errors.Is(err, driverpkg.ErrRuntimeDriverNotCompiled) {
		t.Fatalf("StopSandbox error = %v, code=%v; want unimplemented typed error", err, connect.CodeOf(err))
	}
	loaded, err = bridge.store.GetSandbox(ctx, session.Summary.ID)
	if err != nil || loaded.Summary.VMStatus != domain.VMStatusRunning || loaded.Summary.RuntimeRef != "original-runtime-ref" {
		t.Fatalf("unsupported stop changed summary: %#v, %v", loaded, err)
	}
}

func TestSandboxRPCBridgeCapabilityGuideIsBestEffort(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)
	bridge.cap = testCapabilityProvider{
		target: "agent-compose:9100",
		guide: func(context.Context, string) ([]byte, error) {
			return nil, errors.New("octobus unavailable")
		},
	}

	sandbox, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{Title: "best-effort", CapsetIDs: []string{"dev"}}, domain.SandboxTypeManual)
	if err != nil {
		t.Fatalf("create session must not fail when guide rendering fails: %v", err)
	}
	session, err := bridge.store.GetSandbox(ctx, sandbox.Summary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(capabilities.SandboxGuidePath(session)); !os.IsNotExist(err) {
		t.Fatalf("expected no capability guide when provider fails, stat err = %v", err)
	}
	events, err := bridge.store.ListEvents(ctx, session.Summary.ID)
	if err != nil {
		t.Fatalf("ListEvents returned error: %v", err)
	}
	found := false
	for _, event := range events {
		if event.Type == "capability.guide.warning" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected capability guide warning event, got %#v", events)
	}
}

func TestSandboxRPCBridgeCapabilityGuideRoutesManagedScopeAndMergesBestEffort(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)
	var gotScope capabilities.GuideScope
	bridge.cap = scopedTestCapabilityProvider{
		testCapabilityProvider: testCapabilityProvider{
			target: "agent-compose:9100",
			guide: func(context.Context, string) ([]byte, error) {
				t.Fatalf("unqualified capset must route through the scoped provider")
				return nil, nil
			},
		},
		guideForScope: func(_ context.Context, scope capabilities.GuideScope, declaration string) ([]byte, error) {
			gotScope = scope
			if declaration == "broken/fail" {
				return nil, errors.New("unavailable")
			}
			return []byte("project guide for " + declaration), nil
		},
	}

	root := t.TempDir()
	sandbox := &domain.Sandbox{Summary: domain.SandboxSummary{
		ID:            "sandbox-scoped-guide",
		WorkspacePath: filepath.Join(root, "workspace"),
		Tags: []domain.SandboxTag{
			{Name: "project", Value: "project-1"},
			{Name: domain.AgentSandboxTagID, Value: "agent-1"},
		},
	}}
	runs.WriteCapabilityGuide(ctx, runs.CapabilityGuideDeps{Provider: bridge.cap}, sandbox, []string{"legacy", "internal/dev", "broken/fail"})

	guide, err := os.ReadFile(capabilities.SandboxGuidePath(sandbox))
	if err != nil {
		t.Fatalf("read merged guide: %v", err)
	}
	if gotScope != (capabilities.GuideScope{ProjectID: "project-1", AgentID: "agent-1"}) {
		t.Fatalf("guide scope = %#v", gotScope)
	}
	if content := string(guide); !strings.Contains(content, "project guide for legacy") || !strings.Contains(content, "project guide for internal/dev") {
		t.Fatalf("merged guide = %s", content)
	}
}

func TestSandboxRuntimeLivenessAndNotifierBranches(t *testing.T) {
	ctx := context.Background()
	session := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "session-1"}}
	if alive, checked, err := (sandboxRuntimeLiveness{}).IsSandboxAlive(ctx, "boxlite", session, domain.VMState{}); err != nil || alive || checked {
		t.Fatalf("nil runtime liveness = alive %v checked %v err %v", alive, checked, err)
	}
	if alive, checked, err := (sandboxRuntimeLiveness{runtimes: fakeRuntimeProvider{runtime: fakeSessionRuntime{}}}).IsSandboxAlive(ctx, "boxlite", session, domain.VMState{}); err != nil || alive || checked {
		t.Fatalf("runtime without liveness = alive %v checked %v err %v", alive, checked, err)
	}
	runtime := driverRuntimeAdapter{runtime: fakeDriverRuntime{alive: true}}
	if alive, checked, err := (sandboxRuntimeLiveness{runtimes: fakeRuntimeProvider{runtime: runtime}}).IsSandboxAlive(ctx, "microsandbox", session, domain.VMState{}); err != nil || !alive || !checked {
		t.Fatalf("driver runtime adapter liveness = alive %v checked %v err %v", alive, checked, err)
	}
	unsupported := driverRuntimeAdapter{runtime: &gracefulStopRuntimeFake{exec: successfulControlExec}}
	if alive, checked, err := (sandboxRuntimeLiveness{runtimes: fakeRuntimeProvider{runtime: unsupported}}).IsSandboxAlive(ctx, "boxlite", session, domain.VMState{}); err != nil || alive || checked {
		t.Fatalf("unsupported driver runtime liveness = alive %v checked %v err %v", alive, checked, err)
	}

	streams := sandboxes.NewStreamBrokerForTest()
	events, unsubscribe := streams.Subscribe("session-1")
	defer unsubscribe()
	notifier := sandboxLifecycleNotifier{streams: streams}
	notifier.PublishSandboxUpdated(&session.Summary)
	got := <-events
	if got.EventType != sandboxes.WatchEventTypeSandboxUpdated || got.Sandbox.ID != "session-1" {
		t.Fatalf("session update event = %#v", got)
	}
	notifier.PublishEventAdded("session-1", domain.SandboxEvent{ID: "event-1", Type: "test.event"})
	got = <-events
	if got.EventType != sandboxes.WatchEventTypeEventAdded || got.Event.ID != "event-1" {
		t.Fatalf("event added = %#v", got)
	}
	notifier.NotifyDashboard("test")
}

func TestSandboxRPCBridgeGetSandboxProxyReportsMissingSandboxAsNotFound(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)

	if _, err := callSandboxRPC(ctx, bridge, "GetSandboxProxy", `{"sandboxId":"deadbeefdead"}`); err == nil {
		t.Fatal("GetSandboxProxy for a missing sandbox returned no error")
	} else {
		if got := connect.CodeOf(err); got != connect.CodeNotFound {
			t.Fatalf("GetSandboxProxy error code = %v, want %v; error = %v", got, connect.CodeNotFound, err)
		}
		// The RPC error message is returned to clients, so the storage path behind the
		// missing sandbox must not travel with it.
		for _, leaked := range []string{"/", "metadata.json", "read session metadata"} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("GetSandboxProxy error %q leaks %q", err, leaked)
			}
		}
	}

	_, err := bridge.ResumeSandbox(ctx, "deadbeefdead")
	if err == nil {
		t.Fatal("ResumeSandbox for a missing sandbox returned no error")
	}
	if got := connect.CodeOf(err); got != connect.CodeNotFound {
		t.Fatalf("ResumeSandbox missing sandbox code = %v, want %v; err = %v", got, connect.CodeNotFound, err)
	}
	if !apierror.IsNotApplied(err) {
		t.Fatalf("ResumeSandbox missing sandbox error = %v, want NotApplied marker", err)
	}
}

func newTestSandboxRPCBridge(t *testing.T) (*SandboxRPCBridge, *fakeRPCSandboxDriver) {
	t.Helper()
	root := t.TempDir()
	config := &appconfig.Config{
		DataRoot:             root,
		SandboxRoot:          filepath.Join(root, "sandboxes"),
		DbAddr:               filepath.Join(root, "data.db"),
		RuntimeDriver:        driverpkg.RuntimeDriverDocker,
		DefaultImage:         "agent-compose-test:latest",
		BoxliteHome:          filepath.Join(root, "boxlite"),
		GuestWorkspacePath:   "/workspace",
		GuestStateRoot:       "/state",
		JupyterGuestPort:     8888,
		RuntimeBaseURL:       "http://agent-compose.test:7410",
		SandboxStartTimeout:  time.Second,
		SandboxStopTimeout:   time.Second,
		JupyterProxyBasePath: "/agent-compose/session",
	}
	if err := os.MkdirAll(config.SandboxRoot, 0o755); err != nil {
		t.Fatalf("create sandbox root: %v", err)
	}
	configDB, store, err := testutil.OpenStores(t, config)
	if err != nil {
		t.Fatalf("open test storage: %v", err)
	}
	driver := &fakeRPCSandboxDriver{}
	streams := sandboxes.NewStreamBrokerForTest()
	agentExecutor := NewAgentExecutor(config, store, streams, NewAgentRunner(AgentRunnerDeps{
		Config:   config,
		Store:    store,
		ConfigDB: configDB,
		Agents:   configDB,
		Runtimes: nil,
	}))
	var bridge *SandboxRPCBridge
	lifecycle := &sandboxes.Lifecycle{
		Config:           config,
		Store:            store,
		WorkspaceEnsurer: workspaces.NewProvisioner(config, configDB, store),
		Driver:           driver,
		Liveness:         NewSandboxRuntimeLiveness(nil),
		TokenRevoker:     configDB,
		Notifier:         NewSandboxLifecycleNotifier(streams, nil),
		GuideWriter: NewCapabilityGuideWriter(CapabilityGuideWriterDeps{
			ProviderFunc: func() capabilities.Provider {
				if bridge != nil {
					return bridge.cap
				}
				return nil
			},
			Store:         store,
			Streams:       streams,
			Config:        config,
			AgentExecutor: agentExecutor,
		}),
		PrepareAgentEnvironment: agentExecutor.PrepareSandboxAgentEnvironmentFromTags,
		Locks:                   sandboxes.NewLifecycleLocks(),
		DetachedRuns:            configDB,
	}
	bridge = NewSandboxRPCBridge(SandboxRPCBridgeDeps{
		Config:        config,
		Store:         store,
		ConfigDB:      configDB,
		Streams:       streams,
		Cap:           testCapabilityProvider{},
		AgentExecutor: agentExecutor,
		Lifecycle:     lifecycle,
	})
	return bridge, driver
}

// projectTestDaemonLLMConfig materializes a test bridge's configured daemon LLM
// environment into its catalog, the way app startup does before preparing any
// agent.
func projectTestDaemonLLMConfig(t *testing.T, ctx context.Context, bridge *SandboxRPCBridge) {
	t.Helper()
	if err := llms.ProjectDaemonLLMConfig(ctx, bridge.config, bridge.configDB); err != nil {
		t.Fatalf("project daemon llm config: %v", err)
	}
}

func TestSandboxRPCBridgeCapabilityGuideFromHTTPProvider(t *testing.T) {
	ctx := context.Background()
	bridge, _ := newTestSandboxRPCBridge(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/v1/catalog/dev" && r.URL.Query().Get("format") == "md" {
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte("# Catalog: dev\n\nx-octobus-instance=inst"))
			return
		}
		http.Error(w, "unexpected", http.StatusBadRequest)
	}))
	defer server.Close()
	bridge.cap = capabilities.NewDynamicProvider(staticGatewaySource{addr: server.URL}, "agent-compose:9100")

	sandbox, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{Title: "http-capability", CapsetIDs: []string{"dev"}}, domain.SandboxTypeManual)
	if err != nil {
		t.Fatal(err)
	}
	session, err := bridge.store.GetSandbox(ctx, sandbox.Summary.ID)
	if err != nil {
		t.Fatal(err)
	}
	guide, err := os.ReadFile(capabilities.SandboxGuidePath(session))
	if err != nil {
		t.Fatalf("capability guide not written: %v", err)
	}
	if !strings.Contains(string(guide), "x-octobus-instance=inst") {
		t.Fatalf("capability guide missing routing info: %s", guide)
	}
}

type staticGatewaySource struct {
	addr string
}

func (s staticGatewaySource) GetCapabilityGateway(context.Context) (domain.CapabilityGatewaySettings, error) {
	return domain.CapabilityGatewaySettings{Addr: s.addr}, nil
}

// callSandboxRPC issues a sandbox RPC under a source that names no scheduler.
// Only tests do this; production calls always name the scheduler through
// CallJSONWithSource.
func callSandboxRPC(ctx context.Context, bridge *SandboxRPCBridge, method, requestJSON string) (string, error) {
	return bridge.CallJSONWithSource(ctx, method, requestJSON, domain.SandboxTypeScript)
}
