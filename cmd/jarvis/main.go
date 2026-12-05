package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/monochromegane/jarvis/internal/daemon"
	"github.com/monochromegane/jarvis/internal/hook"
	"github.com/monochromegane/jarvis/internal/task"
)

const usage = `usage:
  jarvis daemon [--claude-args ARGS]
  jarvis ask [--title T] [--kind dev|review|research] REQUEST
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

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	claudeArgs := fs.String("claude-args", "", "extra claude flags, split on spaces, such as \"--model haiku\"")
	fs.Parse(args)
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return daemon.Run(ctx, daemon.Config{Home: home(), JarvisBin: bin, ClaudeArgs: strings.Fields(*claudeArgs)})
}

func runAsk(args []string) error {
	fs := flag.NewFlagSet("ask", flag.ExitOnError)
	title := fs.String("title", "", "task title (default: the request's first line)")
	kind := fs.String("kind", string(task.Research), "dev, review, or research")
	fs.Parse(args)
	t, err := daemon.NewClient(home()).Ask(context.Background(), daemon.AskRequest{
		Request: strings.Join(fs.Args(), " "), Title: *title, Kind: *kind,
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
