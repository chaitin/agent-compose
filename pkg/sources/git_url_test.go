package sources

import "testing"

func TestIsLocalGitURL(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{
		{raw: "", want: false},
		{raw: "/srv/repo.git", want: true},
		{raw: "./repo.git", want: true},
		{raw: "../repo.git", want: true},
		{raw: "~/repo.git", want: true},
		{raw: "repo", want: true},
		{raw: "dir/repo", want: true},
		{raw: "dir/repo:name", want: true},
		{raw: "file:///srv/repo.git", want: true},
		{raw: "file:repo.git", want: true},
		{raw: "FILE:///srv/repo.git", want: true},
		{raw: `C:\repos\project`, want: true},
		{raw: `C:/repos/project`, want: true},
		{raw: "https://github.com/owner/repo.git", want: false},
		{raw: "http://git.example/repo.git", want: false},
		{raw: "ssh://git@github.com/owner/repo.git", want: false},
		{raw: "git://git.example/repo.git", want: false},
		{raw: "git@github.com:owner/repo.git", want: false},
		{raw: "github.com:owner/repo.git", want: false},
		{raw: "host:path", want: false},
		{raw: "ext::sh -c foo", want: false},
	}
	for _, tc := range tests {
		if got := IsLocalGitURL(tc.raw); got != tc.want {
			t.Errorf("IsLocalGitURL(%q) = %t, want %t", tc.raw, got, tc.want)
		}
	}
}
