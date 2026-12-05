package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/monochromegane/jarvis/internal/claude"
	"github.com/monochromegane/jarvis/internal/daemon"
	"github.com/monochromegane/jarvis/internal/hook"
	"github.com/monochromegane/jarvis/internal/inbox"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

const usage = `usage:
  jarvis init
  jarvis up
  jarvis daemon [--claude-args ARGS]
  jarvis ask [--title T] [--kind dev|review|research] [--repo PATH]... REQUEST
  jarvis inbox
  jarvis hook [--title T] working|blocked [question|permission]`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "hook" {
		runHookBestEffort(args)
		return
	}
	var err error
	switch cmd {
	case "init":
		err = runInit()
	case "up":
		err = runUp()
	case "daemon":
		err = runDaemon(args)
	case "ask":
		err = runAsk(args)
	case "inbox":
		err = runInbox()
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "jarvis:", err)
		os.Exit(1)
	}
}

func home() string {
	if h := os.Getenv("JARVIS_HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "jarvis")
}

func runInit() error {
	h, err := filepath.Abs(home())
	if err != nil {
		return err
	}
	inboxDir := filepath.Join(h, "inbox")
	for _, d := range []string{filepath.Join(h, "tasks"), inboxDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := inbox.Install(inboxDir); err != nil {
		return err
	}
	if _, err := exec.LookPath("jarvis"); err != nil {
		fmt.Fprintln(os.Stderr, "warning: jarvis is not on PATH; the inbox skill runs `jarvis ask` from PATH")
	}
	trusted, err := claude.Trusted(h)
	if err != nil {
		return err
	}
	if trusted {
		fmt.Printf("Claude already trusts %s\n", h)
	} else {
		tty, err := os.Open("/dev/tty")
		if err != nil {
			return fmt.Errorf("Claude must ask whether to trust %s, which needs a terminal; run jarvis init in one: %w", h, err)
		}
		tty.Close()
		fmt.Fprintf(os.Stderr, "Claude will ask whether to trust %s. Choose yes, then type /exit.\n", h)
		c := exec.Command("claude")
		c.Dir, c.Stdin, c.Stdout, c.Stderr = h, os.Stdin, os.Stdout, os.Stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("claude: %w", err)
		}
		if trusted, err = claude.Trusted(h); err != nil {
			return err
		}
		if !trusted {
			return fmt.Errorf("%s is still not trusted by Claude; run jarvis init again and choose yes", h)
		}
	}
	fmt.Println("Next: run jarvis up")
	return nil
}

func runUp() error {
	h, err := filepath.Abs(home())
	if err != nil {
		return err
	}
	inboxDir := filepath.Join(h, "inbox")
	if _, err := os.Stat(filepath.Join(inboxDir, "CLAUDE.md")); err != nil {
		return fmt.Errorf("%s is not set up; run jarvis init first: %w", inboxDir, err)
	}
	ctx := context.Background()
	const label = "JARVIS"
	sessions, err := rex.Sessions(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(sessions, func(s rex.Session) bool { return s.Label == label }) {
		fmt.Printf("The %s session is already open in Rex\n", label)
		return nil
	}
	bin, err := executable()
	if err != nil {
		return err
	}
	env := []string{"env", "JARVIS_HOME=" + h}
	inboxClaude := []string{"claude", "--permission-mode", "dontAsk",
		"--allowedTools", "Skill(jarvis-ask)", "Bash(jarvis ask:*)", "Bash(jarvis inbox)"}
	created, err := rex.New(ctx, label, inboxDir, append(env, inboxClaude...))
	if err != nil {
		return err
	}
	if _, err := daemon.NewClient(h).List(ctx); err == nil {
		fmt.Println("jarvisd is already running elsewhere; not starting another")
	} else if err := rex.Split(ctx, created.Session, created.Block, 25, append(env, bin, "daemon")); err != nil {
		return err
	}
	fmt.Printf("Opened the %s session in Rex\n", label)
	return nil
}

func executable() (string, error) {
	bin, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(bin)
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	claudeArgs := fs.String("claude-args", "", "extra claude flags, split on spaces, such as \"--model haiku\"")
	fs.Parse(args)
	bin, err := executable()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return daemon.Run(ctx, daemon.Config{Home: home(), JarvisBin: bin, ClaudeArgs: strings.Fields(*claudeArgs)})
}

func runAsk(args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	title := fs.String("title", "", "task title (default: the request's first line)")
	kind := fs.String("kind", string(task.Research), "dev, review, or research")
	var repos []string
	fs.Func("repo", "local repository the task reads; repeatable", func(p string) error {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		if abs, err = filepath.EvalSymlinks(abs); err != nil {
			return err
		}
		repos = append(repos, abs)
		return nil
	})
	fs.Parse(args)
	t, err := daemon.NewClient(home()).Ask(context.Background(), daemon.AskRequest{
		Request: strings.Join(fs.Args(), " "), Title: *title, Kind: *kind, Repos: repos,
	})
	if err != nil {
		return err
	}
	fmt.Println(t.ID)
	return nil
}

func runInbox() error {
	ts, err := daemon.NewClient(home()).List(context.Background())
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTITLE\tKIND\tPHASE\tREX SESSION")
	for _, t := range ts {
		sess := "-"
		if t.Session != nil {
			sess = string(t.Session.RexSession)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.Title, t.Kind, t.Phase, sess)
	}
	return w.Flush()
}

func runHookBestEffort(args []string) {
	if err := runHook(args); err != nil {
		fmt.Fprintln(os.Stderr, "jarvis hook:", err)
	}
}

func runHook(args []string) error {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	title := fs.String("title", "", "task title shown in Rex")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return fmt.Errorf("want STATE [KIND], got %q", fs.Args())
	}
	st, err := hook.ParseState(fs.Arg(0))
	if err != nil {
		return err
	}
	k, err := hook.ParseKind(fs.Arg(1))
	if err != nil {
		return err
	}
	msg := hook.Message(st, k, hook.ReadInput(os.Stdin))
	return hook.Write(hook.Report{State: st, Kind: k, Title: *title, Msg: msg})
}
