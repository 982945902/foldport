package jev

import (
	"encoding/json"
	"testing"
)

func TestGitFileRead(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    bool
	}{
		{"git show HEAD:src/main.go", true},
		{"git -C '/workspace with spaces' --no-pager show --no-color 'release:src/file name.go' -- | nl -ba", true},
		{`git show ":0:src/file name.go" | cat -n`, true},
		{`git show "HEAD:'"`, true},
		{"git show 'main@{12:00}:src/main.go'", true},
		{"git show HEAD", false},
		{"git show HEAD -- src/main.go", false},
		{"git show --pretty=format:%H", false},
		{"git show ':/fix bug'", false},
		{"git show 'main@{12:00}'", false},
		{"git show 'HEAD^{/fix: typo}'", false},
		{"git show HEAD:", false},
		{"git show HEAD:src/main.go > snapshot", false},
		{"git show HEAD:src/main.go && make", false},
		{"git show HEAD:src/main.go | grep package", false},
		{`git show "HEAD:$FILE"`, false},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args, _ := json.Marshal(map[string]string{"command": tc.command})
			if got := isGitFileRead("bash", string(args)); got != tc.want {
				t.Fatalf("isGitFileRead = %v, want %v", got, tc.want)
			}
		})
	}
	const args = `{"cmd":"git show HEAD:src/main.go"}`
	if !isGitFileRead("functions.exec_command", args) || isGitFileRead("vendor.bash", args) {
		t.Fatal("Git read protection must be scoped to recognized shell tools")
	}
}
