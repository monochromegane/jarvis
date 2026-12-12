package ghq_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/monochromegane/jarvis/internal/ghq"
	"github.com/monochromegane/jarvis/internal/task"
)

func TestFindLooksUpTheClonesOfTheRepositorysHost(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case "$4" in
github.com/owner/beacon) echo /src/github.com/owner/beacon ;;
ghes.example.com/owner/beacon) echo /src/ghes.example.com/owner/beacon ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ghq"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for repo, want := range map[task.Repo]string{
		"owner/beacon":                  "/src/github.com/owner/beacon",
		"ghes.example.com/owner/beacon": "/src/ghes.example.com/owner/beacon",
	} {
		if got, err := ghq.Find(t.Context(), repo); err != nil || got != want {
			t.Errorf("Find(%s) = %q, %v; want %q", repo, got, err, want)
		}
	}
	if got, err := ghq.Find(t.Context(), "other.example.com/owner/beacon"); err == nil {
		t.Errorf("Find(other.example.com/owner/beacon) = %q, want an error for no clone", got)
	}
}
