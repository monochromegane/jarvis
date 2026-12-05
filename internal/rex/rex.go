package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
)

type (
	SessionID string
	WindowID  string
	BlockID   string
)

type Created struct {
	Session SessionID
	Window  WindowID
	Block   BlockID
}

func New(ctx context.Context, label, cwd string, cmd []string) (Created, error) {
	args := append([]string{"new", label, "--cwd", cwd, "--json", "--"}, cmd...)
	out, err := run(ctx, args...)
	if err != nil {
		return Created{}, err
	}
	return parseNew(out)
}

func parseNew(out []byte) (Created, error) {
	var v struct {
		SessionID      SessionID `json:"session_id"`
		InitialWindows []struct {
			WindowID WindowID  `json:"window_id"`
			BlockIDs []BlockID `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Created{}, fmt.Errorf("parse rex new output: %w", err)
	}
	if v.SessionID == "" || len(v.InitialWindows) != 1 || len(v.InitialWindows[0].BlockIDs) != 1 {
		return Created{}, fmt.Errorf("rex new: want one session, window, and block, got %s", out)
	}
	w := v.InitialWindows[0]
	return Created{Session: v.SessionID, Window: w.WindowID, Block: w.BlockIDs[0]}, nil
}

func FindSession(ctx context.Context, label string) (SessionID, bool, error) {
	out, err := run(ctx, "ls", "--json")
	if err != nil {
		return "", false, err
	}
	return findSession(out, label)
}

func findSession(out []byte, label string) (SessionID, bool, error) {
	var v struct {
		Sessions []struct {
			SessionID SessionID `json:"session_id"`
			Label     string    `json:"label"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", false, fmt.Errorf("parse rex ls output: %w", err)
	}
	for _, s := range v.Sessions {
		if s.Label == label {
			return s.SessionID, true, nil
		}
	}
	return "", false, nil
}

func Split(ctx context.Context, session SessionID, anchor BlockID, ratio int, cmd []string) error {
	args := append([]string{"split", "-s", string(session), "-b", string(anchor),
		"--split", "below", "--ratio", strconv.Itoa(ratio), "--focus=false", "--"}, cmd...)
	_, err := run(ctx, args...)
	return err
}

func run(ctx context.Context, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "rex", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("rex %s: %w: %s", args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}
