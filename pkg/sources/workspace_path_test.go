package sources

import (
	"path/filepath"
	"testing"
)

func TestCleanLocalWorkspacePath(t *testing.T) {
	for _, test := range []struct {
		raw     string
		want    string
		wantErr string
	}{
		{raw: ".", want: "."},
		{raw: " src/../workspace ", want: "workspace"},
		{raw: "nested/..", want: "."},
		{raw: "..workspace", want: "..workspace"},
		{raw: "nested/workspace", want: filepath.Join("nested", "workspace")},
		{raw: " ", wantErr: "local workspace path is required"},
		{raw: "/workspace", wantErr: `local workspace path "/workspace" must be relative`},
		{raw: "..", wantErr: `local workspace path ".." escapes project root`},
		{raw: " nested/../../outside ", wantErr: `local workspace path "nested/../../outside" escapes project root`},
	} {
		t.Run(test.raw, func(t *testing.T) {
			got, err := CleanLocalWorkspacePath(test.raw, "project root")
			if test.wantErr != "" {
				if err == nil || err.Error() != test.wantErr {
					t.Fatalf("CleanLocalWorkspacePath(%q) = %q, %v; want error %q", test.raw, got, err, test.wantErr)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("CleanLocalWorkspacePath(%q) = %q, %v; want %q", test.raw, got, err, test.want)
			}
		})
	}
}
