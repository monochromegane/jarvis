package claude_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/monochromegane/jarvis/internal/claude"
)

func TestTrusted(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	trusted := filepath.Join(root, "trusted")
	child := filepath.Join(trusted, "tasks", "t-1")
	declined := filepath.Join(root, "declined")
	other := filepath.Join(root, "other")
	for _, d := range []string{child, declined, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(trusted, link); err != nil {
		t.Fatal(err)
	}

	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	cfg := map[string]any{"projects": map[string]any{
		trusted:  map[string]any{"hasTrustDialogAccepted": true},
		declined: map[string]any{"hasTrustDialogAccepted": false},
	}}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, ".claude.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		dir  string
		want bool
	}{
		{"exact dir", trusted, true},
		{"descendant of trusted dir", child, true},
		{"symlink to trusted dir", link, true},
		{"declined", declined, false},
		{"untrusted", other, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := claude.Trusted(tt.dir)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Trusted(%s) = %v, want %v", tt.dir, got, tt.want)
			}
		})
	}
}

func TestTrustedMissingConfig(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	got, err := claude.Trusted(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got {
		t.Error("Trusted = true without a config file")
	}
}
