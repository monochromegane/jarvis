package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestAskRejectsBadRepos(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "a", "repo")
	other := filepath.Join(root, "b", "repo")
	file := filepath.Join(root, "file")
	for _, d := range []string{repo, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	for name, repos := range map[string][]string{
		"relative":       {"repo"},
		"missing":        {filepath.Join(root, "missing")},
		"file":           {file},
		"duplicate name": {repo, other},
	} {
		t.Run(name, func(t *testing.T) {
			body, _ := json.Marshal(AskRequest{Request: "read it", Kind: "research", Repos: repos})
			w := httptest.NewRecorder()
			(&server{}).handleAsk(w, httptest.NewRequest(http.MethodPost, "/tasks", bytes.NewReader(body)))
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d (%s)", w.Code, http.StatusBadRequest, w.Body)
			}
		})
	}
}

func TestPrepareHomeRestrictsExistingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "jarvis")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrepareHome(home); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("home mode = %o, want 700", got)
	}
}
