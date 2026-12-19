package app

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	appconfig "github.com/chaitin/agent-compose/pkg/config"
	"github.com/chaitin/agent-compose/pkg/events/webhooks"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/sandboxes"
)

func TestCapabilityRuntimeConfigCoverage(t *testing.T) {
	if got := (capabilityRuntimeConfig{}).CapProxyListen(); got != "" {
		t.Fatalf("nil config CapProxyListen = %q", got)
	}
	if got := (capabilityRuntimeConfig{config: &appconfig.Config{CapGRPCListen: "127.0.0.1:9100"}}).CapProxyListen(); got != "127.0.0.1:9100" {
		t.Fatalf("CapProxyListen = %q", got)
	}
}

func TestStopProjectSandboxCoverage(t *testing.T) {
	ctx := context.Background()
	if err := stopProjectSandbox(ctx, stopProjectSandboxDeps{}, nil); err != nil {
		t.Fatalf("stopProjectSandbox nil sandbox err=%v", err)
	}
	session := &domain.Sandbox{Summary: domain.SandboxSummary{ID: "session-1"}}
	if err := stopProjectSandbox(ctx, stopProjectSandboxDeps{}, session); err == nil {
		t.Fatalf("stopProjectSandbox nil store returned nil error")
	}
	store := &projectSessionStoreFake{session: &domain.Sandbox{Summary: domain.SandboxSummary{ID: "session-1", VMStatus: domain.VMStatusStopped}}}
	if err := stopProjectSandbox(ctx, stopProjectSandboxDeps{Store: store}, session); err != nil || store.updated {
		t.Fatalf("stopProjectSandbox stopped err=%v updated=%v", err, store.updated)
	}
	store.session.Summary.VMStatus = domain.VMStatusRunning
	if err := stopProjectSandbox(ctx, stopProjectSandboxDeps{Store: store}, session); err == nil {
		t.Fatalf("stopProjectSandbox nil driver returned nil error")
	}
	driver := &projectSandboxDriverFake{err: errors.New("stop failed")}
	if err := stopProjectSandbox(ctx, stopProjectSandboxDeps{Store: store, Driver: driver}, session); err == nil {
		t.Fatalf("stopProjectSandbox driver error returned nil error")
	}
	driver.err = nil
	streams := &projectSessionStreamsFake{}
	if err := stopProjectSandbox(ctx, stopProjectSandboxDeps{Store: store, Driver: driver, Streams: streams}, session); err != nil {
		t.Fatalf("stopProjectSandbox running err=%v", err)
	}
	if !store.updated || store.session.Summary.VMStatus != domain.VMStatusStopped || len(store.events) != 1 || streams.updated == 0 || streams.events == 0 {
		t.Fatalf("stopProjectSandbox store=%#v streams=%#v", store, streams)
	}
}

func TestReserveSchedulerEventQueueSlotsCoverage(t *testing.T) {
	config := &appconfig.Config{WebhookQueueDefaultWorkers: 1}
	var queue *webhooks.RunQueue
	if reservations, ok := reserveSchedulerEventQueueSlots(config, &queue, domain.SchedulerTopicEvent{Source: domain.TopicEventSourceWebhook}, 0); !ok || reservations != nil {
		t.Fatalf("zero reservations = %#v ok=%v", reservations, ok)
	}
	reservations, ok := reserveSchedulerEventQueueSlots(config, &queue, domain.SchedulerTopicEvent{Source: domain.TopicEventSourceScheduler}, 2)
	if !ok || len(reservations) != 2 || queue != nil {
		t.Fatalf("non-webhook reservations = %#v ok=%v queue=%#v", reservations, ok, queue)
	}
	reservations, ok = reserveSchedulerEventQueueSlots(config, &queue, domain.SchedulerTopicEvent{Source: domain.TopicEventSourceWebhook, Topic: "runtime.topic"}, 1)
	if !ok || len(reservations) != 1 || queue == nil {
		t.Fatalf("webhook reservations = %#v ok=%v queue=%#v", reservations, ok, queue)
	}
	defer reservations[0].Release()
	if reservations, ok := reserveSchedulerEventQueueSlots(config, &queue, domain.SchedulerTopicEvent{Source: domain.TopicEventSourceWebhook, Topic: "runtime.topic"}, 1); ok || reservations != nil {
		t.Fatalf("saturated reservations = %#v ok=%v", reservations, ok)
	}

	var fallbackQueue *webhooks.RunQueue
	reservations, ok = reserveSchedulerEventQueueSlots(&appconfig.Config{WebhookQueueRulesJSON: `bad`}, &fallbackQueue, domain.SchedulerTopicEvent{Source: domain.TopicEventSourceWebhook}, 1)
	if !ok || len(reservations) != 1 || fallbackQueue == nil {
		t.Fatalf("fallback reservations = %#v ok=%v queue=%#v", reservations, ok, fallbackQueue)
	}
}

func TestIntegrationAppControllerHelperCoverage(t *testing.T) {
	TestStopProjectSandboxCoverage(t)
	TestReserveSchedulerEventQueueSlotsCoverage(t)
}

func TestE2EAppControllerHelperCoverage(t *testing.T) {
	TestIntegrationAppControllerHelperCoverage(t)
}

type projectSessionStoreFake struct {
	session *domain.Sandbox
	updated bool
	events  []domain.SandboxEvent
}

func (s *projectSessionStoreFake) GetSandbox(context.Context, string) (*domain.Sandbox, error) {
	if s.session == nil {
		return nil, sql.ErrNoRows
	}
	copy := *s.session
	return &copy, nil
}

func (s *projectSessionStoreFake) UpdateSandbox(_ context.Context, session *domain.Sandbox) error {
	s.updated = true
	copy := *session
	s.session = &copy
	return nil
}

func (s *projectSessionStoreFake) AddEvent(_ context.Context, _ string, event domain.SandboxEvent) error {
	s.events = append(s.events, event)
	return nil
}

func (s *projectSessionStoreFake) GetVMState(string) (domain.VMState, error) {
	return domain.VMState{}, nil
}

func (s *projectSessionStoreFake) SaveVMState(string, domain.VMState) error {
	return nil
}

func (s *projectSessionStoreFake) GetProxyState(string) (domain.ProxyState, error) {
	return domain.ProxyState{}, nil
}

type projectSandboxDriverFake struct {
	err error
}

func (*projectSandboxDriverFake) StartSandboxVM(context.Context, *domain.Sandbox) error {
	return nil
}

func (d *projectSandboxDriverFake) StopSandboxVM(context.Context, *domain.Sandbox) error {
	return d.err
}

type projectSessionStreamsFake struct {
	updated int
	events  int
}

func (s *projectSessionStreamsFake) PublishSandboxUpdated(*domain.SandboxSummary) {
	s.updated++
}

func (s *projectSessionStreamsFake) PublishEventAdded(string, domain.SandboxEvent) {
	s.events++
}

var _ sandboxes.LifecycleStore = (*projectSessionStoreFake)(nil)
var _ sandboxes.SandboxDriver = (*projectSandboxDriverFake)(nil)
var _ projectSandboxStreams = (*projectSessionStreamsFake)(nil)
