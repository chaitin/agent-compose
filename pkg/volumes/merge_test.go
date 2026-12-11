package volumes

import (
	"strings"
	"testing"

	domain "github.com/chaitin/agent-compose/pkg/model"
)

func TestMergeMountSpecsOverlaysLaterGroupsByTarget(t *testing.T) {
	first := domain.VolumeMountSpec{Type: domain.VolumeMountTypeBind, Source: "./first", Target: "/workspace/data"}
	second := domain.VolumeMountSpec{Type: domain.VolumeMountTypeBind, Source: "./second", Target: "/workspace/other"}
	override := domain.VolumeMountSpec{Type: domain.VolumeMountTypeVolume, Source: "cache", Target: " /workspace/data "}

	merged, err := MergeMountSpecs([]domain.VolumeMountSpec{first, second}, []domain.VolumeMountSpec{override})
	if err != nil {
		t.Fatalf("MergeMountSpecs returned error: %v", err)
	}
	if len(merged) != 2 {
		t.Fatalf("merged mounts = %#v, want two mounts", merged)
	}
	if merged[0].Type != domain.VolumeMountTypeVolume || merged[0].Source != "cache" || merged[0].Target != "/workspace/data" {
		t.Fatalf("overridden mount = %#v, want the later group's volume mount", merged[0])
	}
	if merged[1].Target != "/workspace/other" {
		t.Fatalf("second mount = %#v, want the earlier group's mount", merged[1])
	}
}

func TestMergeMountSpecsRejectsInvalidGroups(t *testing.T) {
	if _, err := MergeMountSpecs(nil, nil); err != nil {
		t.Fatalf("MergeMountSpecs(nil, nil) returned error: %v", err)
	}
	_, err := MergeMountSpecs([]domain.VolumeMountSpec{{Type: domain.VolumeMountTypeBind, Target: "/workspace/data"}})
	if err == nil || !strings.Contains(err.Error(), "bind mount source is required") {
		t.Fatalf("MergeMountSpecs error = %v, want the bind source failure", err)
	}
}
