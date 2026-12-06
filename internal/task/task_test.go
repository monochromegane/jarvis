package task_test

import (
	"testing"

	"github.com/monochromegane/jarvis/internal/task"
)

func TestParsePR(t *testing.T) {
	got, err := task.ParsePR("owner/beacon#12")
	if err != nil || got != (task.PR{Repo: "owner/beacon", Number: 12}) || got.String() != "owner/beacon#12" {
		t.Errorf("ParsePR(owner/beacon#12) = %+v, %v", got, err)
	}
	for _, s := range []string{"owner/beacon", "beacon#12", "owner/beacon#", "owner/beacon#0", "owner/beacon#x", "https://github.com/owner/beacon/pull/12"} {
		if _, err := task.ParsePR(s); err == nil {
			t.Errorf("ParsePR(%q) succeeded", s)
		}
	}
}
