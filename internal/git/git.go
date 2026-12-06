package git

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

func CheckBranchName(ctx context.Context, name string) error {
	_, err := run(ctx, "check-ref-format", "--branch", name)
	return err
}

func Fetch(ctx context.Context, clone string) error {
	_, err := run(ctx, "-C", clone, "fetch", "origin")
	return err
}

func DefaultBranch(ctx context.Context, clone string) (string, error) {
	if out, err := run(ctx, "-C", clone, "symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD"); err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	out, err := run(ctx, "-C", clone, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	return parseRemoteHead(out)
}

func parseRemoteHead(out []byte) (string, error) {
	line, _, _ := strings.Cut(string(out), "\n")
	ref, ok := strings.CutSuffix(line, "\tHEAD")
	if !ok {
		return "", fmt.Errorf("parse git ls-remote --symref output %q", out)
	}
	branch, ok := strings.CutPrefix(ref, "ref: refs/heads/")
	if !ok || branch == "" {
		return "", fmt.Errorf("parse git ls-remote --symref output %q", out)
	}
	return "origin/" + branch, nil
}

func AddWorktree(ctx context.Context, clone, dir, branch, base string) error {
	_, err := run(ctx, "-C", clone, "worktree", "add", "--no-track", "-b", branch, dir, base)
	return err
}

func RemoveWorktree(ctx context.Context, clone, dir, branch string) error {
	if _, err := run(ctx, "-C", clone, "worktree", "remove", "--force", dir); err != nil {
		return err
	}
	_, err := run(ctx, "-C", clone, "branch", "-D", branch)
	return err
}

func run(ctx context.Context, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}
