package events

import (
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestRunQueueConfigMatchingAndReservation(t *testing.T) {
	queue, err := NewRunQueueFromConfig(
		1,
		`[{"name":"github-main","workers":1,"match":{"topic":"webhook.github.*","provider":"github","payload":{"body.ref":"main","body.count":2,"body.ok":true,"body.none":null}}}]`,
	)
	if err != nil {
		t.Fatalf("NewRunQueueFromConfig returned error: %v", err)
	}
	event := domain.SchedulerTopicEvent{
		Topic:    "webhook.github.push",
		Provider: "github",
		Payload:  map[string]any{"body": map[string]any{"ref": "main", "count": float64(2), "ok": true, "none": nil}},
	}
	name, workers := queue.Match(event)
	if name != "github-main" || workers != 1 {
		t.Fatalf("queue match name=%q workers=%d", name, workers)
	}
	reservation, ok := queue.Reserve(event)
	if !ok || reservation == nil {
		t.Fatalf("first reservation failed")
	}
	if _, ok := queue.Reserve(event); ok {
		t.Fatalf("second reservation should be blocked")
	}
	reservation.Release()
	if _, ok := queue.Reserve(event); !ok {
		t.Fatalf("reservation after release failed")
	}
	for _, reservation := range NoopReservations(2) {
		reservation.Release()
	}
	if _, err := NewRunQueueFromConfig(8, `bad`); err == nil {
		t.Fatalf("expected bad queue json error")
	}
	if _, err := normalizeQueueRule(queueRuleConfig{Name: "bad", Workers: 0, Match: queueMatchConfig{Topic: "webhook.github."}}); err == nil {
		t.Fatalf("expected invalid worker count")
	}
	if value, ok := payloadPathScalar(event.Payload, "body.ref"); !ok || value != "main" {
		t.Fatalf("payloadPathScalar value=%q ok=%v", value, ok)
	}
	if _, ok := payloadPathScalar(event.Payload, "body."); ok {
		t.Fatalf("expected invalid payload path")
	}
}
