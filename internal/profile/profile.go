package profile

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

//go:embed files
var files embed.FS

type Profile struct {
	Name       string
	Settings   map[string]any
	PromptFile string
}

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func Install(profilesDir string) error {
	root, err := fs.Sub(files, "files")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(profilesDir, 0o755); err != nil {
		return err
	}
	entries, err := fs.ReadDir(root, ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := install(root, profilesDir, e.Name()); err != nil {
			return err
		}
	}
	return nil
}

func install(root fs.FS, profilesDir, name string) error {
	target := filepath.Join(profilesDir, name)
	_, err := os.Stat(target)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.MkdirTemp(profilesDir, "."+name+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	entries, err := fs.ReadDir(root, name)
	if err != nil {
		return err
	}
	for _, e := range entries {
		b, err := fs.ReadFile(root, name+"/"+e.Name())
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, e.Name()), b, 0o644); err != nil {
			return err
		}
	}
	return os.Rename(tmp, target)
}

func Load(profilesDir, name string) (Profile, error) {
	if !validName.MatchString(name) {
		return Profile{}, fmt.Errorf("invalid profile name %q: want lowercase letters, digits, '-' and '_'", name)
	}
	dir := filepath.Join(profilesDir, name)
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return Profile{}, fmt.Errorf("no profile %s: %s is missing (jarvis init installs the default profiles)", name, filepath.Join(dir, "settings.json"))
	}
	if err != nil {
		return Profile{}, err
	}
	var settings map[string]any
	if err := json.Unmarshal(b, &settings); err != nil {
		return Profile{}, fmt.Errorf("profile %s: settings.json: %w", name, err)
	}
	if settings == nil {
		return Profile{}, fmt.Errorf("profile %s: settings.json must hold a JSON object", name)
	}
	p := Profile{Name: name, Settings: settings}
	prompt, err := filepath.Abs(filepath.Join(dir, "prompt.md"))
	if err != nil {
		return Profile{}, err
	}
	if _, err := os.Stat(prompt); err == nil {
		p.PromptFile = prompt
	} else if !errors.Is(err, os.ErrNotExist) {
		return Profile{}, err
	}
	return p, nil
}
