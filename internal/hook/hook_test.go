package hook_test

import (
	"testing"

	"github.com/monochromegane/jarvis/internal/hook"
)

func TestEncode(t *testing.T) {
	tests := []struct {
		name string
		r    hook.Report
		want string
	}{
		{
			name: "blocked with kind",
			r:    hook.Report{State: hook.Blocked, Kind: hook.Question, Title: "e2e-test", Msg: "2"},
			want: "\x1b]7501;id=jarvis:state=blocked:kind=question:app=jarvis:title=ZTJlLXRlc3Q=:msg=Mg==\x1b\\",
		},
		{
			name: "working without kind, non-ASCII title",
			r:    hook.Report{State: hook.Working, Title: "café", Msg: "go"},
			want: "\x1b]7501;id=jarvis:state=working:app=jarvis:title=Y2Fmw6k=:msg=Z28=\x1b\\",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(hook.Encode(tt.r)); got != tt.want {
				t.Errorf("Encode = %q\nwant     %q", got, tt.want)
			}
		})
	}
}
