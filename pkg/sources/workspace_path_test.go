package sources

import (
	"path/filepath"
	"strings"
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
			for _, entry := range []struct {
				name    string
				clean   func(string) (string, error)
				wantErr string
			}{
				{name: "project", clean: CleanLocalWorkspacePath, wantErr: test.wantErr},
				{name: "source", clean: CleanLocalWorkspaceSourcePath, wantErr: strings.ReplaceAll(test.wantErr, "project root", "project source root")},
			} {
				t.Run(entry.name, func(t *testing.T) {
					got, err := entry.clean(test.raw)
					if entry.wantErr != "" {
						if err == nil || err.Error() != entry.wantErr {
							t.Fatalf("clean(%q) = %q, %v; want error %q", test.raw, got, err, entry.wantErr)
						}
						return
					}
					if err != nil || got != test.want {
						t.Fatalf("clean(%q) = %q, %v; want %q", test.raw, got, err, test.want)
					}
				})
			}
		})
	}
}
