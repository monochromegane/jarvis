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
