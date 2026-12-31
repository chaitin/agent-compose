package deployment

import "testing"

func TestResolveMode(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    Mode
		wantErr bool
	}{
		{name: "default", raw: "", want: ModeDocker},
		{name: "docker", raw: "docker", want: ModeDocker},
		{name: "docker trims and lowercases", raw: " Docker ", want: ModeDocker},
		{name: "kubernetes", raw: "k8s", want: ModeK8s},
		{name: "kubernetes trims and lowercases", raw: " K8S ", want: ModeK8s},
		{name: "unknown", raw: "nomad", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveMode(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveMode(%q) returned %q, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveMode(%q) returned error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveMode(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestModeEffective(t *testing.T) {
	if got := Mode("").Effective(); got != ModeDocker {
		t.Fatalf("zero mode effective = %q, want %q", got, ModeDocker)
	}
	if Mode("").IsKubernetes() {
		t.Fatal("zero mode must be the Docker deployment")
	}
	if !ModeK8s.IsKubernetes() {
		t.Fatal("ModeK8s.IsKubernetes() = false")
	}
	if got := ModeK8s.String(); got != "k8s" {
		t.Fatalf("ModeK8s.String() = %q", got)
	}
}
