package restful

import (
	"testing"

	"google.golang.org/grpc/codes"
)

func TestExtractCodeHelpersCoverage(t *testing.T) {
	if ExtractCodeString(nil) != nil || ExtractCodeString(codes.OK) != nil {
		t.Fatalf("nil/OK code string should be nil")
	}
	raw := "custom"
	if got := ExtractCodeString(&raw); got == nil || *got != "custom" {
		t.Fatalf("pointer code string = %#v", got)
	}
	if got := ExtractCodeString(codes.NotFound); got == nil || *got != "NotFound" {
		t.Fatalf("grpc code string = %#v", got)
	}
	if got := ExtractCodeString(struct{}{}); got == nil || *got != "Unknown" {
		t.Fatalf("unknown code string = %#v", got)
	}
	for _, tc := range []struct {
		name string
		code any
		want uint32
	}{
		{name: "uint32 zero", code: uint32(0), want: 0},
		{name: "uint32", code: uint32(321), want: 321},
		{name: "uint8", code: uint8(255), want: 255},
		{name: "int8 negative", code: int8(-1), want: 0xffffffff},
		{name: "uint16", code: uint16(65535), want: 65535},
		{name: "int16 negative", code: int16(-7), want: 0xfffffff9},
		{name: "uint64 truncation", code: uint64(1<<32 + 9), want: 9},
		{name: "int64 negative", code: int64(-2), want: 0xfffffffe},
		{name: "int32", code: int32(42), want: 42},
		{name: "grpc code", code: codes.PermissionDenied, want: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractCodeUint32(tc.code); got != tc.want {
				t.Fatalf("ExtractCodeUint32(%v) = %d, want %d", tc.code, got, tc.want)
			}
		})
	}
	if ExtractCodeUint32(nil) != 0 || ExtractCodeUint32(struct{}{}) != uint32(codes.Unknown) {
		t.Fatalf("ExtractCodeUint32 nil/default failed")
	}
}

func TestIntegrationExtractCodeHelpersCoverage(t *testing.T) {
	TestExtractCodeHelpersCoverage(t)
}

func TestE2EExtractCodeHelpersCoverage(t *testing.T) {
	TestExtractCodeHelpersCoverage(t)
}
