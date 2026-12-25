package agentcomposev2

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestV2FieldNumbersHaveNoUnexplainedGaps(t *testing.T) {
	intentionalGaps := map[protoreflect.FullName]map[protoreflect.FieldNumber]struct{}{
		"agentcompose.v2.AttachAgentRunRequest":  fieldNumberRange(8, 14),
		"agentcompose.v2.AttachAgentRunResponse": fieldNumberRange(7, 14),
		"agentcompose.v2.AttachExecRequest":      fieldNumberRange(8, 14),
		"agentcompose.v2.AttachExecResponse":     fieldNumberRange(7, 14),
		// StreamEvent payload fields start at 10, leaving room for envelope fields.
		"agentcompose.v2.StreamEvent": fieldNumberRange(8, 9),
	}

	assertMessageNumbersHaveNoGaps(t, File_agentcompose_v2_agentcompose_proto.Messages(), intentionalGaps)
	assertEnumNumbersHaveNoGaps(t, File_agentcompose_v2_agentcompose_proto.Enums())
}

func TestV2FreezeFieldLayout(t *testing.T) {
	want := map[protoreflect.FullName]map[protoreflect.Name]protoreflect.FieldNumber{
		"agentcompose.v2.ProjectScheduler":         {"enabled": 4, "description": 7},
		"agentcompose.v2.GetSchedulerRequest":      {"project": 1, "agent_name": 2, "scheduler_id": 3},
		"agentcompose.v2.ProjectSpec":              {"agents": 3, "octobus_servers": 7},
		"agentcompose.v2.RunAgentRequest":          {"env": 5, "payload_json": 16, "correlation_id": 19},
		"agentcompose.v2.StartSchedulerRunRequest": {"client_request_id": 5, "correlation_id": 6},
		"agentcompose.v2.StartAgentRunRequest":     {"run": 1, "interactive": 2},
		"agentcompose.v2.ListRunsRequest":          {"scheduler_id": 3, "sandbox_id": 10, "scheduler_run_id": 11},
		"agentcompose.v2.RunSummary":               {"exit_code": 11, "sandbox_short_id": 21, "scheduler_run_id": 22, "correlation_id": 25},
		"agentcompose.v2.SchedulerRun": {
			"client_request_id": 19, "correlation_id": 20, "trigger_event_id": 21,
			"trigger_topic": 22, "trigger_publisher_run_id": 23, "trigger_publisher_type": 24,
		},
		"agentcompose.v2.StreamEvent": {
			"sandbox_removed": 19, "execution_event_changed": 20,
		},
		"agentcompose.v2.ListCorrelationEventsRequest":  {"correlation_id": 1, "limit": 2},
		"agentcompose.v2.ListCorrelationEventsResponse": {"events": 1, "truncated": 2},
		"agentcompose.v2.ExecutionEvent": {
			"event_id": 1, "correlation_id": 2, "parent_event_id": 3,
			"publisher_type": 4, "publisher_project_id": 5, "publisher_run_id": 6,
			"topic": 7, "occurred_at": 8, "dispatch_status": 9, "dispatch_reason": 10,
		},
		"agentcompose.v2.StreamExecutionEventChanged": {
			"event_id": 1, "publisher_type": 2, "publisher_project_id": 3, "publisher_run_id": 4,
		},
		"agentcompose.v2.TranscriptEvent":          {"name": 3, "created_at": 5},
		"agentcompose.v2.ListImagesResponse":       {"store_status": 3},
		"agentcompose.v2.PruneCachesRequest":       {"force": 2},
		"agentcompose.v2.CacheItem":                {"status": 10, "warnings": 16},
		"agentcompose.v2.SchedulerRunPruneStats":   {"scheduler_events": 2},
		"agentcompose.v2.SchedulerRunPruneResidue": {"scheduler_id": 1},
		"agentcompose.v2.SandboxSpec":              {"stopped_runtime_policy": 1, "network": 2},
		"agentcompose.v2.SandboxNetworkSpec":       {"default": 1, "allow": 2},
		"agentcompose.v2.SandboxNetworkAllowSpec":  {"host": 1, "port": 2, "protocol": 3, "allowed_ips": 4, "transport": 10},
		"agentcompose.v2.SandboxNetworkDenySpec":   {"host": 1, "port": 2, "binaries": 4, "transport": 5},
		"agentcompose.v2.DeclaredNetworkAllowance": {"endpoint": 1, "allowed_ips": 3, "transport": 10},
		"agentcompose.v2.DeclaredNetworkDenial":    {"endpoint": 1, "sources": 3, "binaries": 4, "transport": 5},
		"agentcompose.v2.GetEngineCapabilitiesResponse": {
			"drivers": 1, "providers": 2, "compiled_drivers": 3,
			"compiled_drivers_note": 4, "captured_at": 5, "observations": 6,
		},
		"agentcompose.v2.EngineCapability": {
			"dimension": 1, "enforced": 2, "mechanism": 3, "preconditions": 4,
			"observed": 5, "default_behavior": 6, "state": 7, "source": 8,
		},
		"agentcompose.v2.EngineObservedCapability": {
			"dimension": 1, "state": 2, "enforced": 3, "mechanism": 4,
			"preconditions": 5, "observed": 6, "missing": 7, "source": 8,
		},
		"agentcompose.v2.EngineDriverCapabilities":   {"driver": 1, "capabilities": 2},
		"agentcompose.v2.EngineProviderCapabilities": {"provider": 1, "preferred_protocols": 2, "features": 3},
		"agentcompose.v2.EngineProviderFeature":      {"feature": 1, "supported": 2},
		"agentcompose.v2.AttachAgentRunRequest":      {"start": 1, "cancel": 7, "client_frame_id": 15},
		"agentcompose.v2.AttachAgentRunResponse":     {"started": 1, "error": 6, "server_frame_id": 15, "created_at": 16},
		"agentcompose.v2.AttachExecRequest":          {"start": 1, "human_message": 7, "client_frame_id": 15},
		"agentcompose.v2.AttachExecResponse":         {"started": 1, "agent_turn_completed": 6, "server_frame_id": 15, "created_at": 16},
	}

	messages := File_agentcompose_v2_agentcompose_proto.Messages()
	for messageName, fields := range want {
		message := messages.ByName(messageName.Name())
		if message == nil {
			t.Fatalf("message %s not found", messageName)
		}
		for fieldName, number := range fields {
			field := message.Fields().ByName(fieldName)
			if field == nil {
				t.Errorf("%s.%s not found", messageName, fieldName)
				continue
			}
			if field.Number() != number {
				t.Errorf("%s.%s number = %d, want %d", messageName, fieldName, field.Number(), number)
			}
		}
	}

	value := File_agentcompose_v2_agentcompose_proto.Enums().ByName("CacheDomain").Values().ByName("CACHE_DOMAIN_SKILL_ARTIFACT_CACHE")
	if value.Number() != 4 {
		t.Errorf("CACHE_DOMAIN_SKILL_ARTIFACT_CACHE number = %d, want 4", value.Number())
	}

	wantEnums := map[protoreflect.Name]map[protoreflect.Name]protoreflect.EnumNumber{
		"ExecutionEventDispatchStatus": {
			"EXECUTION_EVENT_DISPATCH_STATUS_UNSPECIFIED":       0,
			"EXECUTION_EVENT_DISPATCH_STATUS_PENDING":           1,
			"EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHING_TO_BUS": 2,
			"EXECUTION_EVENT_DISPATCH_STATUS_RETRYING":          3,
			"EXECUTION_EVENT_DISPATCH_STATUS_PUBLISHED_TO_BUS":  4,
			"EXECUTION_EVENT_DISPATCH_STATUS_NO_SUBSCRIBER":     5,
			"EXECUTION_EVENT_DISPATCH_STATUS_DEAD_LETTER":       6,
			"EXECUTION_EVENT_DISPATCH_STATUS_CANCELED":          7,
		},
		"ExecutionEventDispatchReason": {
			"EXECUTION_EVENT_DISPATCH_REASON_UNSPECIFIED":            0,
			"EXECUTION_EVENT_DISPATCH_REASON_NO_SUBSCRIBER":          1,
			"EXECUTION_EVENT_DISPATCH_REASON_INVALID_PAYLOAD":        2,
			"EXECUTION_EVENT_DISPATCH_REASON_TARGET_UNAVAILABLE":     3,
			"EXECUTION_EVENT_DISPATCH_REASON_ATTEMPTS_EXHAUSTED":     4,
			"EXECUTION_EVENT_DISPATCH_REASON_MAX_HOP_DEPTH_EXCEEDED": 5,
			"EXECUTION_EVENT_DISPATCH_REASON_CANCELED_BY_CALLER":     6,
			"EXECUTION_EVENT_DISPATCH_REASON_SCHEDULER_BUSY":         7,
			"EXECUTION_EVENT_DISPATCH_REASON_QUEUE_FULL":             8,
			"EXECUTION_EVENT_DISPATCH_REASON_DELIVERY_ERROR":         9,
		},
	}
	enums := File_agentcompose_v2_agentcompose_proto.Enums()
	for enumName, values := range wantEnums {
		enum := enums.ByName(enumName)
		if enum == nil {
			t.Fatalf("enum %s not found", enumName)
		}
		for valueName, number := range values {
			ev := enum.Values().ByName(valueName)
			if ev == nil {
				t.Errorf("%s.%s not found", enumName, valueName)
				continue
			}
			if ev.Number() != number {
				t.Errorf("%s.%s number = %d, want %d", enumName, valueName, ev.Number(), number)
			}
		}
	}
}

func TestV2SchedulerPruneFieldRenameContract(t *testing.T) {
	tests := []struct {
		messageName protoreflect.Name
		fieldName   protoreflect.Name
		legacyName  protoreflect.Name
		number      protoreflect.FieldNumber
		jsonName    string
	}{
		{messageName: "SchedulerRunPruneStats", fieldName: "scheduler_events", legacyName: "loader_events", number: 2, jsonName: "schedulerEvents"},
		{messageName: "SchedulerRunPruneResidue", fieldName: "scheduler_id", legacyName: "loader_id", number: 1, jsonName: "schedulerId"},
	}
	messages := File_agentcompose_v2_agentcompose_proto.Messages()
	for _, tt := range tests {
		t.Run(string(tt.messageName), func(t *testing.T) {
			message := messages.ByName(tt.messageName)
			if message == nil {
				t.Fatalf("message %s not found", tt.messageName)
			}
			field := message.Fields().ByName(tt.fieldName)
			if field == nil {
				t.Fatalf("field %s.%s not found", tt.messageName, tt.fieldName)
			}
			if field.Number() != tt.number || field.JSONName() != tt.jsonName {
				t.Errorf("%s.%s number/json_name = %d/%q, want %d/%q", tt.messageName, tt.fieldName, field.Number(), field.JSONName(), tt.number, tt.jsonName)
			}
			if legacy := message.Fields().ByName(tt.legacyName); legacy != nil {
				t.Errorf("legacy field %s.%s is still present", tt.messageName, tt.legacyName)
			}
		})
	}
}

func assertMessageNumbersHaveNoGaps(t *testing.T, messages protoreflect.MessageDescriptors, intentional map[protoreflect.FullName]map[protoreflect.FieldNumber]struct{}) {
	t.Helper()
	for messageIndex := 0; messageIndex < messages.Len(); messageIndex++ {
		message := messages.Get(messageIndex)
		fields := message.Fields()
		var maximum protoreflect.FieldNumber
		present := make(map[protoreflect.FieldNumber]struct{}, fields.Len())
		for fieldIndex := 0; fieldIndex < fields.Len(); fieldIndex++ {
			number := fields.Get(fieldIndex).Number()
			present[number] = struct{}{}
			if number > maximum {
				maximum = number
			}
		}
		for number := protoreflect.FieldNumber(1); number <= maximum; number++ {
			if _, ok := present[number]; ok {
				continue
			}
			if message.ReservedRanges().Has(number) {
				continue
			}
			if _, ok := intentional[message.FullName()][number]; !ok {
				t.Errorf("%s has unexplained field-number gap at %d", message.FullName(), number)
			}
		}
		assertMessageNumbersHaveNoGaps(t, message.Messages(), intentional)
		assertEnumNumbersHaveNoGaps(t, message.Enums())
	}
}

func assertEnumNumbersHaveNoGaps(t *testing.T, enums protoreflect.EnumDescriptors) {
	t.Helper()
	for enumIndex := 0; enumIndex < enums.Len(); enumIndex++ {
		enum := enums.Get(enumIndex)
		values := enum.Values()
		var maximum protoreflect.EnumNumber
		present := make(map[protoreflect.EnumNumber]struct{}, values.Len())
		for valueIndex := 0; valueIndex < values.Len(); valueIndex++ {
			number := values.Get(valueIndex).Number()
			present[number] = struct{}{}
			if number > maximum {
				maximum = number
			}
		}
		for number := protoreflect.EnumNumber(0); number <= maximum; number++ {
			if _, ok := present[number]; ok {
				continue
			}
			if !enum.ReservedRanges().Has(number) {
				t.Errorf("%s has unexplained enum-number gap at %d", enum.FullName(), number)
			}
		}
	}
}

func fieldNumberRange(first, last protoreflect.FieldNumber) map[protoreflect.FieldNumber]struct{} {
	if first > last {
		panic(fmt.Sprintf("invalid field-number range %d..%d", first, last))
	}
	numbers := make(map[protoreflect.FieldNumber]struct{}, last-first+1)
	for number := first; number <= last; number++ {
		numbers[number] = struct{}{}
	}
	return numbers
}
