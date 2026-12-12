package rex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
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

// Without --window, Rex shows the program's terminal title as the first window's name.
func New(ctx context.Context, label, cwd string, cmd []string) (Created, error) {
	args := append([]string{"new", label, "--window", label, "--cwd", cwd, "--json", "--"}, cmd...)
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

func NewWindow(ctx context.Context, session SessionID, label, cwd string, cmd []string) (WindowID, BlockID, error) {
	args := []string{"window", "new", "-s", string(session), label, "--cwd", cwd, "--focus=false", "--json"}
	if len(cmd) > 0 {
		args = append(append(args, "--"), cmd...)
	}
	out, err := run(ctx, args...)
	if err != nil {
		return "", "", err
	}
	return parseNewWindow(out)
}

func parseNewWindow(out []byte) (WindowID, BlockID, error) {
	var v struct {
		WindowID WindowID  `json:"window_id"`
		BlockIDs []BlockID `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.WindowID == "" || len(v.BlockIDs) != 1 || v.BlockIDs[0] == "" {
		return "", "", fmt.Errorf("parse rex window new output %q: want one window and block: %v", out, err)
	}
	return v.WindowID, v.BlockIDs[0], nil
}

func CloseWindow(ctx context.Context, session SessionID, window WindowID) error {
	_, err := run(ctx, "window", "close", "-s", string(session), string(window))
	return err
}

type Session struct {
	ID    SessionID `json:"session_id"`
	Label string    `json:"label"`
}

func Sessions(ctx context.Context) ([]Session, error) {
	out, err := run(ctx, "ls", "--json")
	if err != nil {
		return nil, err
	}
	return parseSessions(out)
}

func parseSessions(out []byte) ([]Session, error) {
	var v struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("parse rex ls output: %w", err)
	}
	return v.Sessions, nil
}

func Kill(ctx context.Context, session SessionID) error {
	_, err := run(ctx, "kill", string(session))
	return err
}

func RenameWindow(ctx context.Context, session SessionID, window WindowID, label string) error {
	_, err := run(ctx, "window", "rename", "-s", string(session), string(window), label)
	return err
}

func BlockSession(ctx context.Context, block BlockID) (SessionID, error) {
	out, err := run(ctx, "block", "inspect", string(block), "--json")
	if err != nil {
		return "", err
	}
	var v struct {
		SessionID SessionID `json:"session_id"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.SessionID == "" {
		return "", fmt.Errorf("parse rex block inspect output %q: %v", out, err)
	}
	return v.SessionID, nil
}

func Split(ctx context.Context, session SessionID, anchor BlockID, ratio int, cmd []string) error {
	args := append([]string{"split", "-s", string(session), "-b", string(anchor),
		"--split", "below", "--ratio", strconv.Itoa(ratio), "--focus=false", "--"}, cmd...)
	_, err := run(ctx, args...)
	return err
}

func SplitWindow(ctx context.Context, session SessionID, window WindowID, cwd string, cmd []string) (BlockID, error) {
	args := append([]string{"split", "-s", string(session), "-w", string(window), "--cwd", cwd, "--focus=false", "--json", "--"}, cmd...)
	out, err := run(ctx, args...)
	if err != nil {
		return "", err
	}
	return parseSplit(out)
}

func parseSplit(out []byte) (BlockID, error) {
	var v struct {
		BlockIDs []BlockID `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &v); err != nil || len(v.BlockIDs) != 1 || v.BlockIDs[0] == "" {
		return "", fmt.Errorf("parse rex split output %q: want one block: %v", out, err)
	}
	return v.BlockIDs[0], nil
}

func CloseBlock(ctx context.Context, session SessionID, block BlockID) error {
	_, err := run(ctx, "block", "close", "-s", string(session), string(block))
	return err
}

// Text goes through stdin because rex parses a TEXT argument starting with - as a flag.
// Enter is a separate key press: Claude takes long text as a paste and keeps a trailing CR in it.
func Submit(ctx context.Context, session SessionID, block BlockID, text string) error {
	if _, err := runWithStdin(ctx, strings.NewReader(text), "block", "send", "-s", string(session), "-b", string(block)); err != nil {
		return err
	}
	_, err := run(ctx, "block", "send-key", "-s", string(session), "-b", string(block), "enter")
	return err
}

func run(ctx context.Context, args ...string) ([]byte, error) {
	return runWithStdin(ctx, nil, args...)
}

func runWithStdin(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "rex", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("rex %s: %w: %s", args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return stdout.Bytes(), nil
}
