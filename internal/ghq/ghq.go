package ghq

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/monochromegane/jarvis/internal/task"
)

func Find(ctx context.Context, repo task.Repo) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "ghq", "list", "--full-path", "--exact", repo.Host()+"/"+repo.Owner()+"/"+repo.Name())
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("ghq list: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	out := strings.TrimSpace(stdout.String())
	if out == "" {
		return "", fmt.Errorf("no local clone of %s; clone it with ghq get first", repo)
	}
	paths := strings.Split(out, "\n")
	if len(paths) == 1 {
		return paths[0], nil
	}
	return "", fmt.Errorf("%s matches several clones: %s", repo, strings.Join(paths, ", "))
}
