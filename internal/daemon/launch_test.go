package daemon

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestWithHooksAppendsJarvisHooksToProfileHooks(t *testing.T) {
	profileSettings := map[string]any{}
	if err := json.Unmarshal([]byte(`{
		"model": "opus",
		"permissions": {"deny": ["Bash(git push:*)"]},
		"hooks": {
			"Stop": [{"hooks": [{"type": "command", "command": "mine-stop"}]}],
			"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "mine-pre"}]}]
		}
	}`), &profileSettings); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(profileSettings)
	jarvis := map[string][]any{
		"Stop":         {map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "jarvis-stop"}}}},
		"Notification": {map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "jarvis-note"}}}},
	}
	got, err := withHooks(profileSettings, jarvis)
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, _ := json.Marshal(got)
	var gotAny, want any
	json.Unmarshal(gotJSON, &gotAny)
	json.Unmarshal([]byte(`{
		"model": "opus",
		"permissions": {"deny": ["Bash(git push:*)"]},
		"hooks": {
			"Stop": [
				{"hooks": [{"type": "command", "command": "mine-stop"}]},
				{"hooks": [{"type": "command", "command": "jarvis-stop"}]}
			],
			"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "mine-pre"}]}],
			"Notification": [{"hooks": [{"type": "command", "command": "jarvis-note"}]}]
		}
	}`), &want)
	if !reflect.DeepEqual(gotAny, want) {
		t.Errorf("merged = %s", gotJSON)
	}
	if after, _ := json.Marshal(profileSettings); !bytes.Equal(before, after) {
		t.Errorf("profile settings changed to %s, want %s", after, before)
	}

	noHooks, err := withHooks(map[string]any{"model": "opus"}, jarvis)
	if err != nil {
		t.Fatal(err)
	}
	if hooks, _ := noHooks["hooks"].(map[string]any); len(hooks) != 2 || noHooks["model"] != "opus" {
		t.Errorf("merged without profile hooks = %v", noHooks)
	}
}
