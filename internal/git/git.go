package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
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
		if _, serr := os.Stat(dir); !errors.Is(serr, os.ErrNotExist) {
			return err
		}
		if _, err := run(ctx, "-C", clone, "worktree", "prune"); err != nil {
			return err
		}
	}
	if _, err := run(ctx, "-C", clone, "branch", "-D", branch); err != nil {
		if exists, xerr := branchExists(ctx, clone, branch); xerr != nil || exists {
			return err
		}
	}
	return nil
}

func Dirty(ctx context.Context, dir string) (bool, error) {
	out, err := run(ctx, "-C", dir, "status", "--porcelain")
	return len(bytes.TrimSpace(out)) > 0, err
}

func CommitsOnNoRemote(ctx context.Context, clone, branch string) (int, error) {
	if exists, err := branchExists(ctx, clone, branch); err != nil || !exists {
		return 0, err
	}
	out, err := run(ctx, "-C", clone, "rev-list", "refs/heads/"+branch, "--not", "--remotes")
	if err != nil {
		return 0, err
	}
	return len(strings.Fields(string(out))), nil
}

func branchExists(ctx context.Context, clone, branch string) (bool, error) {
	_, err := run(ctx, "-C", clone, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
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
