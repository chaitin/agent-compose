package adapters

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/deployment"
	driverpkg "github.com/chaitin/agent-compose/pkg/driver"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/schedulers"
)

func TestSandboxRPCBridgeRejectsUncompiledDriverBeforePersistence(t *testing.T) {
	ctx := context.Background()
	bridge, runtime := newTestSandboxRPCBridge(t)

	assertSandboxCount := func(want int) {
		t.Helper()
		result, err := bridge.store.ListSandboxes(ctx, domain.SandboxListOptions{Limit: 100})
		if err != nil {
			t.Fatalf("ListSandboxes returned error: %v", err)
		}
		if result.TotalCount != want || len(result.Sandboxes) != want {
			t.Fatalf("sandbox store count = %d/%d, want %d", result.TotalCount, len(result.Sandboxes), want)
		}
	}

	assertSandboxCount(0)
	for _, driver := range []string{driverpkg.RuntimeDriverBoxlite, driverpkg.RuntimeDriverMicrosandbox} {
		t.Run(driver, func(t *testing.T) {
			if driverpkg.IsRuntimeDriverCompiled(driver) {
				t.Skipf("runtime driver %s is compiled in this build", driver)
			}
			_, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{
				Title:  "must not persist",
				Driver: driver,
			}, domain.SandboxTypeManual)
			assertUncompiledDriverConnectError(t, err, driver)
			assertSandboxCount(0)
			if len(runtime.startCalls) != 0 {
				t.Fatalf("StartSandboxVM calls = %#v, want none", runtime.startCalls)
			}
		})
	}

	t.Run("invalid name remains invalid argument", func(t *testing.T) {
		_, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{Driver: "future-runtime"}, domain.SandboxTypeManual)
		if connect.CodeOf(err) != connect.CodeInvalidArgument || errors.Is(err, domain.ErrUnsupported) || errors.Is(err, driverpkg.ErrRuntimeDriverNotCompiled) {
			t.Fatalf("invalid driver error = %v, code=%v; want InvalidArgument only", err, connect.CodeOf(err))
		}
		assertSandboxCount(0)
	})
}

func assertUncompiledDriverConnectError(t *testing.T, err error, driver string) {
	t.Helper()
	if connect.CodeOf(err) != connect.CodeUnimplemented || !errors.Is(err, domain.ErrUnsupported) || !errors.Is(err, driverpkg.ErrRuntimeDriverNotCompiled) {
		t.Fatalf("driver %q error = %v, code=%v; want unimplemented unsupported/not-compiled", driver, err, connect.CodeOf(err))
	}
	var notCompiled *driverpkg.RuntimeDriverNotCompiledError
	if !errors.As(err, &notCompiled) || notCompiled.Driver != driver {
		t.Fatalf("driver %q typed error = %#v", driver, notCompiled)
	}
}

func TestSandboxRPCBridgeSelectsDriverByDeploymentMode(t *testing.T) {
	ctx := context.Background()
	assertSandboxCount := func(t *testing.T, bridge *SandboxRPCBridge, want int) {
		t.Helper()
		result, err := bridge.store.ListSandboxes(ctx, domain.SandboxListOptions{Limit: 100})
		if err != nil {
			t.Fatalf("ListSandboxes returned error: %v", err)
		}
		if result.TotalCount != want || len(result.Sandboxes) != want {
			t.Fatalf("sandbox store count = %d/%d, want %d", result.TotalCount, len(result.Sandboxes), want)
		}
	}

	t.Run("docker deployment rejects explicit k8s driver before persistence", func(t *testing.T) {
		bridge, runtime := newTestSandboxRPCBridge(t)
		_, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{
			Title:  "must not persist",
			Driver: driverpkg.RuntimeDriverK8s,
		}, domain.SandboxTypeManual)
		if err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "k8s is a deployment mode") {
			t.Fatalf("k8s create error = %v, code=%v; want InvalidArgument k8s deployment-mode rejection", err, connect.CodeOf(err))
		}
		assertSandboxCount(t, bridge, 0)
		if len(runtime.startCalls) != 0 {
			t.Fatalf("StartSandboxVM calls = %#v, want none", runtime.startCalls)
		}
	})

	t.Run("k8s deployment rejects explicit local driver before persistence", func(t *testing.T) {
		bridge, runtime := newTestSandboxRPCBridge(t)
		bridge.config.DeploymentMode = deployment.ModeK8s
		bridge.config.RuntimeDriver = driverpkg.RuntimeDriverK8s
		_, err := bridge.createSandbox(ctx, sandboxRPCCreateRequest{
			Title:  "must not persist",
			Driver: driverpkg.RuntimeDriverDocker,
		}, domain.SandboxTypeManual)
		if err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "not supported in k8s deployment mode") {
			t.Fatalf("docker create error = %v, code=%v; want InvalidArgument k8s deployment rejection", err, connect.CodeOf(err))
		}
		assertSandboxCount(t, bridge, 0)
		if len(runtime.startCalls) != 0 {
			t.Fatalf("StartSandboxVM calls = %#v, want none", runtime.startCalls)
		}
	})

	t.Run("k8s deployment defaults omitted driver to k8s", func(t *testing.T) {
		if !driverpkg.IsRuntimeDriverCompiled(driverpkg.RuntimeDriverK8s) {
			t.Skip("k8s runtime is not compiled in this build")
		}
		bridge, _ := newTestSandboxRPCBridge(t)
		bridge.config.DeploymentMode = deployment.ModeK8s
		bridge.config.RuntimeDriver = driverpkg.RuntimeDriverK8s
		cfg, err := bridge.resolveSandboxCreateAgentConfig(ctx, sandboxRPCCreateRequest{Title: "k8s default"}, schedulers.SandboxCreationContext{})
		if err != nil {
			t.Fatalf("resolveSandboxCreateAgentConfig returned error: %v", err)
		}
		if cfg.Driver != driverpkg.RuntimeDriverK8s {
			t.Fatalf("resolved driver = %q, want %q", cfg.Driver, driverpkg.RuntimeDriverK8s)
		}
	})
}
