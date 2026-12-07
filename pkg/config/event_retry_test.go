package config

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/samber/do/v2"

	"github.com/chaitin/agent-compose/pkg/events"
)

func TestNewConfigEventRetryMaxAttempts(t *testing.T) {
	for _, test := range []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{raw: "", want: events.DefaultEventMaxAttempts},
		{raw: "3", want: 3},
		{raw: "0", wantErr: true},
		{raw: "-1", wantErr: true},
		{raw: "many", wantErr: true},
	} {
		t.Run(test.raw, func(t *testing.T) {
			t.Setenv("DATA_ROOT", filepath.Join(t.TempDir(), "data"))
			t.Setenv(eventDispatchMaxAttemptsName, test.raw)
			di := do.New()
			do.ProvideValue(di, slog.Default())
			config, err := NewConfig(di)
			if test.wantErr {
				if err == nil {
					t.Fatalf("NewConfig accepted %s=%q", eventDispatchMaxAttemptsName, test.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("NewConfig: %v", err)
			}
			if config.EventRetry.MaxAttempts != test.want {
				t.Fatalf("EventRetry.MaxAttempts = %d, want %d", config.EventRetry.MaxAttempts, test.want)
			}
		})
	}
}
