package daemon

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/monochromegane/jarvis/internal/profile"
	"github.com/monochromegane/jarvis/internal/task"
)

func agentSettingsFile(taskDir string, id task.AgentID) string {
	return filepath.Join(taskDir, ".jarvis", "agents", string(id)+".json")
}

func agentPromptFile(taskDir string, id task.AgentID) string {
	return filepath.Join(taskDir, ".jarvis", "agents", string(id)+".md")
}

func instructionsFile(home, profile string) string {
	return filepath.Join(home, "instructions", profile+".md")
}

type launch struct {
	agent        task.Agent
	settings     map[string]any
	systemPrompt string
}

func newLaunch(home string, p profile.Profile, title string) (launch, error) {
	settings, err := withHooks(p.Settings, jarvisHooks(title))
	if err != nil {
		return launch{}, fmt.Errorf("profile %s: %v", p.Name, err)
	}
	prompt, err := systemPrompt(home, p)
	if err != nil {
		return launch{}, err
	}
	a := task.Agent{ID: task.NewAgentID(), ClaudeID: newUUID(), Profile: p.Name}
	return launch{agent: a, settings: settings, systemPrompt: prompt}, nil
}

func systemPrompt(home string, p profile.Profile) (string, error) {
	var parts []string
	for _, f := range []string{p.PromptFile, instructionsFile(home, p.Name)} {
		if f == "" {
			continue
		}
		b, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if t := strings.TrimSpace(string(b)); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return strings.Join(parts, "\n\n") + "\n", nil
}

func (s *server) writeLaunch(taskDir string, refs []task.Ref, l launch, prompt string) ([]string, error) {
	settingsFile := agentSettingsFile(taskDir, l.agent.ID)
	if err := writeJSON(settingsFile, l.settings); err != nil {
		return nil, err
	}
	cmd := append([]string{"claude"}, s.cfg.ClaudeArgs...)
	for _, r := range refs {
		cmd = append(cmd, "--add-dir", r.Source)
	}
	if l.agent.ForkedFrom != "" {
		cmd = append(cmd, "--resume", string(l.agent.ForkedFrom), "--fork-session")
	}
	cmd = append(cmd, "--session-id", string(l.agent.ClaudeID), "--settings", settingsFile)
	if l.systemPrompt != "" {
		promptFile := agentPromptFile(taskDir, l.agent.ID)
		if err := os.WriteFile(promptFile, []byte(l.systemPrompt), 0o644); err != nil {
			return nil, err
		}
		cmd = append(cmd, "--append-system-prompt-file", promptFile)
	}
	if p := strings.TrimSpace(prompt); p != "" {
		cmd = append(cmd, "--", p)
	}
	return cmd, nil
}

func removeLaunch(taskDir string, id task.AgentID) error {
	err := os.Remove(agentPromptFile(taskDir, id))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return errors.Join(os.Remove(agentSettingsFile(taskDir, id)), err)
}

func jarvisHooks(title string) map[string][]any {
	group := func(matcher string, args ...string) []any {
		cmd := "jarvis hook --title " + shellQuote(title) + " " + strings.Join(args, " ")
		g := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd}}}
		if matcher != "" {
			g["matcher"] = matcher
		}
		return []any{g}
	}
	return map[string][]any{
		"UserPromptSubmit": group("", "working"),
		"Stop":             group("", "blocked", "question"),
		"Notification":     group("permission_prompt", "blocked", "permission"),
	}
}

// withHooks exists because claude applies only the last --settings it is given.
func withHooks(settings map[string]any, hooks map[string][]any) (map[string]any, error) {
	merged := map[string]any{}
	if h, ok := settings["hooks"]; ok {
		m, ok := h.(map[string]any)
		if !ok {
			return nil, errors.New("hooks must be an object")
		}
		maps.Copy(merged, m)
	}
	for event, groups := range hooks {
		var own []any
		if g, ok := merged[event]; ok {
			if own, ok = g.([]any); !ok {
				return nil, fmt.Errorf("hooks.%s must be an array", event)
			}
		}
		merged[event] = append(slices.Clone(own), groups...)
	}
	out := maps.Clone(settings)
	out["hooks"] = merged
	return out, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func newUUID() task.ClaudeID {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40 // version 4
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return task.ClaudeID(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]))
}
