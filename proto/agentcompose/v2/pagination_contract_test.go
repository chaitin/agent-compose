package agentcomposev2

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestListRPCsUseUniformPaginationFields(t *testing.T) {
	for serviceIndex := 0; serviceIndex < File_agentcompose_v2_agentcompose_proto.Services().Len(); serviceIndex++ {
		service := File_agentcompose_v2_agentcompose_proto.Services().Get(serviceIndex)
		for methodIndex := 0; methodIndex < service.Methods().Len(); methodIndex++ {
			method := service.Methods().Get(methodIndex)
			if !strings.HasPrefix(string(method.Name()), "List") {
				continue
			}
			if method.FullName() == "agentcompose.v2.RunService.ListRunMessages" {
				// Conversations seek by persisted run/sequence position; offset
				// pagination would skip or repeat messages as history changes.
				assertUint32Field(t, method, method.Input(), "limit")
				for _, field := range []struct {
					message protoreflect.MessageDescriptor
					name    protoreflect.Name
				}{{method.Input(), "page_token"}, {method.Output(), "next_page_token"}} {
					got := field.message.Fields().ByName(field.name)
					if got == nil || got.Kind() != protoreflect.StringKind {
						t.Errorf("%s must expose string %s", field.message.FullName(), field.name)
					}
				}
				assertFieldNameAbsent(t, method, method.Input(), "offset")
				assertFieldNameAbsent(t, method, method.Output(), "total")
				continue
			}
			if method.FullName() == "agentcompose.v2.EventService.ListCorrelationEvents" {
				// Correlation event reads return a single bounded snapshot (up to 1000
				// events ordered by sequence ASC) rather than an offset-paginated
				// collection, so they expose limit + truncated and omit offset/total.
				assertUint32Field(t, method, method.Input(), "limit")
				if got := method.Output().Fields().ByName("truncated"); got == nil || got.Kind() != protoreflect.BoolKind {
					t.Errorf("%s must expose bool truncated", method.Output().FullName())
				}
				assertFieldNameAbsent(t, method, method.Input(), "offset")
				assertFieldNameAbsent(t, method, method.Output(), "total")
				continue
			}
			assertUint32Field(t, method, method.Input(), "offset")
			assertUint32Field(t, method, method.Input(), "limit")
			assertUint32Field(t, method, method.Output(), "total")
			for _, forbidden := range []protoreflect.Name{"cursor", "next_cursor", "next_offset", "has_more", "total_count"} {
				assertFieldNameAbsent(t, method, method.Input(), forbidden)
				assertFieldNameAbsent(t, method, method.Output(), forbidden)
			}
		}
	}
}

func assertFieldNameAbsent(t *testing.T, method protoreflect.MethodDescriptor, message protoreflect.MessageDescriptor, name protoreflect.Name) {
	t.Helper()
	if field := message.Fields().ByName(name); field != nil {
		t.Errorf("%s message %s still exposes %s", method.FullName(), message.FullName(), name)
	}
	reserved := message.ReservedNames()
	for index := 0; index < reserved.Len(); index++ {
		if reserved.Get(index) == name {
			t.Errorf("%s message %s still reserves obsolete pagination name %s", method.FullName(), message.FullName(), name)
		}
	}
}

func assertUint32Field(t *testing.T, method protoreflect.MethodDescriptor, message protoreflect.MessageDescriptor, name protoreflect.Name) {
	t.Helper()
	field := message.Fields().ByName(name)
	if field == nil {
		t.Errorf("%s message %s is missing %s", method.FullName(), message.FullName(), name)
		return
	}
	if field.Kind() != protoreflect.Uint32Kind {
		t.Errorf("%s message %s field %s has kind %s, want uint32", method.FullName(), message.FullName(), name, field.Kind())
	}
}
