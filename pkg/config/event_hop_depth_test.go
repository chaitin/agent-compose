package config

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/events"
)

func TestNewConfigEventMaxHopDepth(t *testing.T) {
	for _, test := range []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{raw: "", want: events.DefaultEventMaxHopDepth},
		{raw: "1", want: 1},
		{raw: "16", want: 16},
		{raw: "0", wantErr: true},
		{raw: "-1", wantErr: true},
		{raw: "deep", wantErr: true},
	} {
		t.Run(test.raw, func(t *testing.T) {
			t.Setenv("DATA_ROOT", filepath.Join(t.TempDir(), "data"))
			t.Setenv(eventDispatchMaxHopDepthName, test.raw)
			di := do.New()
			do.ProvideValue(di, slog.Default())
			cfg, err := NewConfig(di)
			if test.wantErr {
				if err == nil {
					t.Fatalf("NewConfig accepted %s=%q", eventDispatchMaxHopDepthName, test.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewConfig: %v", err)
			}
			if cfg.EventMaxHopDepth != test.want {
				t.Fatalf("EventMaxHopDepth = %d, want %d", cfg.EventMaxHopDepth, test.want)
			}
		})
	}
}
