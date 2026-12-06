package profile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/monochromegane/jarvis/internal/profile"
)

func TestInstallWritesDefaultsAndKeepsUserEdits(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "profiles")
	if err := profile.Install(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main", "shepherd", "reviewer"} {
		p, err := profile.Load(dir, name)
		if err != nil {
			t.Fatalf("Load(%s): %v", name, err)
		}
		if _, ok := p.Settings["permissions"]; !ok {
			t.Errorf("%s settings = %v, want permissions", name, p.Settings)
		}
		if p.PromptFile != filepath.Join(dir, name, "prompt.md") {
			t.Errorf("%s PromptFile = %q", name, p.PromptFile)
		}
	}

	edited := filepath.Join(dir, "main", "settings.json")
	if err := os.WriteFile(edited, []byte(`{"model": "mine"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "main", "prompt.md")); err != nil {
		t.Fatal(err)
	}
	if err := profile.Install(dir); err != nil {
		t.Fatal(err)
	}
	p, err := profile.Load(dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Settings) != 1 || p.Settings["model"] != "mine" {
		t.Errorf("after a second Install, settings = %v, want the user's edit", p.Settings)
	}
	if p.PromptFile != "" {
		t.Errorf("after the user removed prompt.md, PromptFile = %q, want none", p.PromptFile)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Errorf("profiles dir holds %v, want only main, shepherd, and reviewer", entries)
	}
}

func TestLoadRejectsBadProfiles(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "profiles")
	write := func(path, settings string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(settings), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "x", "settings.json"), `{}`)
	write(filepath.Join(dir, "a", "settings.json"), `{}`)
	write(filepath.Join(dir, "array", "settings.json"), `[]`)
	write(filepath.Join(dir, "null", "settings.json"), `null`)
	write(filepath.Join(dir, "broken", "settings.json"), `{`)
	for _, name := range []string{"", "../x", "A", "-a", ".a", "a/", "missing", "array", "null", "broken"} {
		if p, err := profile.Load(dir, name); err == nil {
			t.Errorf("Load(%q) = %+v, want an error", name, p)
		}
	}
	if p, err := profile.Load(dir, "a"); err != nil || p.Name != "a" || p.PromptFile != "" {
		t.Errorf("Load(a) = %+v, %v; want profile a without a prompt", p, err)
	}
}
