package claude

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

func configPath() (string, error) {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, ".claude.json"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".claude.json"), nil
}

func projectsDir() (string, error) {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "projects"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".claude", "projects"), nil
}

// HasConversation reports whether Claude saved the conversation of session id.
// Claude saves one only after its first message, and --resume exits on an id it never saved.
func HasConversation(id string) (bool, error) {
	dir, err := projectsDir()
	if err != nil {
		return false, err
	}
	m, err := filepath.Glob(filepath.Join(dir, "*", id+".jsonl"))
	return len(m) > 0, err
}

// Claude keys folder trust by realpath, and trusting a folder covers its descendants.
func Trusted(dir string) (bool, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return false, err
	}
	path, err := configPath()
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var cfg struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return false, err
	}
	for d := real; ; d = filepath.Dir(d) {
		if cfg.Projects[d].HasTrustDialogAccepted {
			return true, nil
		}
		if filepath.Dir(d) == d {
			return false, nil
		}
	}
}
