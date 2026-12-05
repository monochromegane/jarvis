// Package hook reports a Claude Code session's state to Rex with OSC 7501,
// under its own record id so Claude's native reports do not overwrite it.
package hook

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/monochromegane/jarvis/internal/rex"
)

type State string

const (
	Working State = "working"
	Blocked State = "blocked"
)

func ParseState(s string) (State, error) {
	switch st := State(s); st {
	case Working, Blocked:
		return st, nil
	}
	return "", fmt.Errorf("invalid state %q", s)
}

type Kind string

const (
	NoKind     Kind = ""
	Question   Kind = "question"
	Permission Kind = "permission"
)

func ParseKind(s string) (Kind, error) {
	switch k := Kind(s); k {
	case NoKind, Question, Permission:
		return k, nil
	}
	return NoKind, fmt.Errorf("invalid kind %q", s)
}

type Report struct {
	State State
	Kind  Kind
	Title string
	Msg   string
}

func Encode(r Report) []byte {
	var b strings.Builder
	b.WriteString("\x1b]7501;id=" + rex.StatusRecordID + ":state=" + string(r.State))
	if r.Kind != NoKind {
		b.WriteString(":kind=" + string(r.Kind))
	}
	b.WriteString(":app=jarvis:title=" + base64.StdEncoding.EncodeToString([]byte(r.Title)))
	b.WriteString(":msg=" + base64.StdEncoding.EncodeToString([]byte(r.Msg)))
	b.WriteString("\x1b\\")
	return []byte(b.String())
}

func Message(st State, k Kind, input []byte) string {
	var in struct {
		Prompt               string `json:"prompt"`
		Message              string `json:"message"`
		LastAssistantMessage string `json:"last_assistant_message"`
	}
	json.Unmarshal(input, &in)
	var msg string
	switch {
	case st == Working:
		msg = in.Prompt
	case k == Permission:
		msg = in.Message
	default:
		msg = in.LastAssistantMessage
	}
	if msg == "" {
		msg = string(st)
		if k != NoKind {
			msg += " (" + string(k) + ")"
		}
	}
	return truncate(strings.Join(strings.Fields(msg), " "), 200)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// Write sends the encoded report to the terminal Claude runs in. Hooks have
// no controlling tty, so it walks up the process tree to the nearest ancestor
// that has one.
func Write(r Report) error {
	tty, err := ancestorTTY(os.Getppid())
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tty, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(Encode(r))
	return err
}

func ancestorTTY(pid int) (string, error) {
	for range 8 {
		if pid <= 1 {
			break
		}
		out, err := exec.Command("ps", "-o", "ppid=,tty=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return "", err
		}
		f := strings.Fields(string(out))
		if len(f) != 2 {
			return "", fmt.Errorf("unexpected ps output %q", out)
		}
		if f[1] != "??" && f[1] != "?" {
			return "/dev/" + f[1], nil
		}
		if pid, err = strconv.Atoi(f[0]); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no ancestor of %d has a tty", os.Getppid())
}

func ReadInput(stdin *os.File) []byte {
	if fi, err := stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice != 0 {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(stdin, 1<<20))
	return b
}
