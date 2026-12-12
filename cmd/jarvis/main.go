package main

import (
	"context"
	"errors"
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
	"time"

	"github.com/monochromegane/jarvis/internal/claude"
	"github.com/monochromegane/jarvis/internal/daemon"
	"github.com/monochromegane/jarvis/internal/hook"
	"github.com/monochromegane/jarvis/internal/inbox"
	"github.com/monochromegane/jarvis/internal/profile"
	"github.com/monochromegane/jarvis/internal/rex"
	"github.com/monochromegane/jarvis/internal/task"
)

const usage = `usage:
  jarvis init
  jarvis up
  jarvis daemon [--pr-interval DURATION] [-- CLAUDE_ARG...]
  jarvis task new [--title T] [--kind dev|review|research] [--ref [HOST/]OWNER/REPO]... [--profile P] [REQUEST]
  jarvis task ls
  jarvis task clean [--force] [--done] [TASK...]
  jarvis ws new [--task T] --worktree [HOST/]OWNER/REPO --branch NAME
  jarvis ws new [--task T] --pr [HOST/]OWNER/REPO#NUMBER
  jarvis agent start [--ws W] [--fork] [--profile P] [PROMPT]
  jarvis agent send AGENT MESSAGE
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
	case "task":
		err = runTask(args)
	case "ws":
		err = runWs(args)
	case "agent":
		err = runAgent(args)
	default:
		err = errUsage
	}
	if errors.Is(err, errUsage) {
		if err != errUsage {
			fmt.Fprintln(os.Stderr, "jarvis:", err)
		}
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "jarvis:", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

func runTask(args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "new":
		return runTaskNew(args[1:])
	case "ls":
		return runTaskLs()
	case "clean":
		return runTaskClean(args[1:])
	}
	return errUsage
}

func runWs(args []string) error {
	if len(args) == 0 || args[0] != "new" {
		return errUsage
	}
	return runWsNew(args[1:])
}

func runAgent(args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "start":
		return runAgentStart(args[1:])
	case "send":
		return runAgentSend(args[1:])
	}
	return errUsage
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
	if err := daemon.PrepareHome(h); err != nil {
		return err
	}
	inboxDir := filepath.Join(h, "inbox")
	if err := os.MkdirAll(inboxDir, 0o755); err != nil {
		return err
	}
	if err := inbox.Install(inboxDir); err != nil {
		return err
	}
	if err := profile.Install(daemon.ProfilesDir(h)); err != nil {
		return err
	}
	if _, err := exec.LookPath("jarvis"); err != nil {
		fmt.Fprintln(os.Stderr, "warning: jarvis is not on PATH; the inbox skill runs `jarvis task new` from PATH")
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
	inboxClaude := []string{"JARVIS_INBOX=1", "claude", "--permission-mode", "dontAsk",
		"--allowedTools", "Skill(jarvis-ask)", "Bash(jarvis task new:*)", "Bash(jarvis task ls)", "Bash(jarvis task clean:*)",
		"Bash(jarvis ws new:*)", "Bash(jarvis agent start:*)"}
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
	prInterval := fs.Duration("pr-interval", 3*time.Minute, "how often to check followed pull requests on GitHub")
	fs.Parse(args)
	if *prInterval <= 0 {
		return fmt.Errorf("%w: --pr-interval must be positive", errUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return daemon.Run(ctx, daemon.Config{Home: home(), ClaudeArgs: fs.Args(), PRInterval: *prInterval})
}

func runTaskNew(args []string) error {
	fs := flag.NewFlagSet("task new", flag.ExitOnError)
	title := fs.String("title", "", "task title (default: the request's first line; required with no request)")
	kind := fs.String("kind", string(task.Research), "dev, review, or research")
	var refs []string
	fs.Func("ref", "[host/]owner/repo the task reads, found with ghq; repeatable", func(r string) error {
		refs = append(refs, r)
		return nil
	})
	prof := fs.String("profile", "main", "agent profile, a directory under $JARVIS_HOME/profiles")
	fs.Parse(args)
	t, err := daemon.NewClient(home()).NewTask(context.Background(), daemon.NewTaskRequest{
		Request: strings.Join(fs.Args(), " "), Title: *title, Kind: *kind, Refs: refs, Profile: *prof,
	})
	if err != nil {
		return err
	}
	fmt.Println(t.ID)
	return nil
}

func runWsNew(args []string) error {
	fs := flag.NewFlagSet("ws new", flag.ExitOnError)
	taskID := fs.String("task", "", "task to add the workspace to (default: the task whose Rex session runs this)")
	repo := fs.String("worktree", "", "[host/]owner/repo to check out in a new git worktree, found with ghq")
	branch := fs.String("branch", "", "branch to create for the worktree from the default branch of origin")
	pr := fs.String("pr", "", "[host/]owner/repo#number of a pull request to follow, in the task's directory without a worktree")
	fs.Parse(args)
	if *pr == "" && (*repo == "" || *branch == "") || fs.NArg() > 0 {
		return errUsage
	}
	ctx := context.Background()
	req := daemon.NewWorkspaceRequest{Task: *taskID, Repo: *repo, Branch: *branch, PR: *pr}
	// Rex gives a terminal only REX_BLOCK, and resolves a block ID only within the caller's own session.
	if b := os.Getenv("REX_BLOCK"); *taskID == "" && b != "" {
		s, err := rex.BlockSession(ctx, rex.BlockID(b))
		if err != nil {
			return err
		}
		req.CallerSession = s
	}
	ws, err := daemon.NewClient(home()).NewWorkspace(ctx, req)
	if err != nil {
		return err
	}
	fmt.Println(ws.ID)
	return nil
}

func runAgentStart(args []string) error {
	fs := flag.NewFlagSet("agent start", flag.ExitOnError)
	ws := fs.String("ws", "", "workspace to start the agent in (default: the calling agent's)")
	fork := fs.Bool("fork", false, "resume a fork of the calling agent's conversation")
	prof := fs.String("profile", "main", "agent profile, a directory under $JARVIS_HOME/profiles")
	fs.Parse(args)
	a, err := daemon.NewClient(home()).NewAgent(context.Background(), daemon.NewAgentRequest{
		Workspace: *ws, CallerBlock: rex.BlockID(os.Getenv("REX_BLOCK")), Fork: *fork, Profile: *prof,
		Prompt: strings.Join(fs.Args(), " "),
	})
	if err != nil {
		return err
	}
	fmt.Println(a.ID)
	return nil
}

func runAgentSend(args []string) error {
	if len(args) < 2 {
		return errUsage
	}
	msg := strings.Join(args[1:], " ")
	if strings.TrimSpace(msg) == "" {
		return errUsage
	}
	return daemon.NewClient(home()).Send(context.Background(), daemon.SendRequest{Agent: args[0], Message: msg})
}

func runTaskLs() error {
	ts, err := daemon.NewClient(home()).List(context.Background())
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TASK\tTITLE\tKIND\tPHASE\tWS\tWORKTREE\tPR\tAGENT\tPROFILE")
	for _, t := range ts {
		taskCols := fmt.Sprintf("%s\t%s\t%s\t%s", t.ID, t.Title, t.Kind, t.Phase)
		row := func(ws, worktree, pr, agent, prof string) {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", taskCols, ws, worktree, pr, agent, prof)
			taskCols = "\t\t\t"
		}
		if len(t.Workspaces) == 0 {
			row("-", "-", "-", "-", "-")
		}
		for _, ws := range t.Workspaces {
			worktree := "-"
			if wt := ws.Worktree; wt != nil {
				worktree = fmt.Sprintf("%s@%s", wt.Repo, wt.Branch)
			}
			pr := "-"
			if ws.PR != nil {
				pr = ws.PR.String()
			}
			if ws.Done {
				pr += " (done)"
			}
			if len(ws.Agents) == 0 {
				row(string(ws.ID), worktree, pr, "-", "-")
			}
			for _, a := range ws.Agents {
				row(string(ws.ID), worktree, pr, string(a.ID), a.Profile)
			}
		}
	}
	return w.Flush()
}

func runTaskClean(args []string) error {
	fs := flag.NewFlagSet("task clean", flag.ExitOnError)
	force := fs.Bool("force", false, "discard uncommitted changes and commits on no remote")
	done := fs.Bool("done", false, "clean every task in phase done")
	fs.Parse(args)
	if i := slices.IndexFunc(fs.Args(), func(a string) bool { return strings.HasPrefix(a, "-") }); i >= 0 {
		return fmt.Errorf("%w: flags go before task IDs (%s)", errUsage, fs.Arg(i))
	}
	if fs.NArg() == 0 && !*done {
		return errUsage
	}
	if *force && os.Getenv("JARVIS_INBOX") != "" {
		return errors.New("--force is refused from the inbox; run the command in your own terminal")
	}
	rs, err := daemon.NewClient(home()).Clean(context.Background(), daemon.CleanRequest{Tasks: fs.Args(), Done: *done, Force: *force})
	if err != nil {
		return err
	}
	if len(rs) == 0 {
		fmt.Println("no done task to clean")
	}
	notCleaned := 0
	for _, r := range rs {
		if r.Reason == "" {
			fmt.Printf("%s %s\n", r.Task, r.Outcome)
		} else {
			fmt.Printf("%s %s: %s\n", r.Task, r.Outcome, r.Reason)
		}
		if r.Outcome == daemon.Refused || r.Outcome == daemon.Failed {
			notCleaned++
		}
	}
	if notCleaned > 0 {
		return fmt.Errorf("%d of %d tasks not cleaned", notCleaned, len(rs))
	}
	return nil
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
