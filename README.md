# jarvis

jarvis runs Claude Code sessions for your work inside the Rex terminal. You hand it a request, and it opens a Rex session where Claude prepares the work. Claude stops at each point that needs your judgment, and the tab shows `⏸` until you answer.

## How work is organized

| jarvis | Rex | Meaning |
|---|---|---|
| task | session | One unit of your intent, such as a feature across several repositories or your pull request reviews |
| workspace | window | A place where agents and you work. Its current directory is the task directory or one git worktree |
| agent | block | A Claude Code process in a workspace, started with one profile |

A profile is a directory under `$JARVIS_HOME/profiles/` with Claude settings (`settings.json`) and an optional system prompt (`prompt.md`). `jarvis init` installs these defaults:

- `main` designs and commits in worktrees. It cannot push or write to pull requests. It comments on, creates, or edits issues after you confirm.
- `shepherd` takes over one worktree from `main`. It pushes after you confirm and follows the pull request until it merges.
- `reviewer` reviews someone else's pull request. It posts a review or comment only after you confirm.

Keep your own facts about your environment in `$JARVIS_HOME/instructions/<profile>.md`, for example a command that is not on `PATH` or a permission that needs a role you must assume first. Each agent of that profile gets the file after the profile's `prompt.md` in its system prompt. jarvis reads the file when it starts an agent, so an edit reaches the next agent you start. `jarvis init` never touches the folder.

jarvisd follows the pull request of each workspace. It finds your pull request from the worktree branch. Every few minutes, it tells the workspace's agent about new reviews, comments, failing CI, commits, and review requests. When the pull request closes, jarvisd marks the workspace done.

## Requirements

- macOS or Linux
- Go 1.25 and a C compiler (for SQLite)
- Rex, the terminal that jarvis drives with the `rex` command
- [Claude Code](https://docs.anthropic.com/en/docs/claude-code) (`claude`)
- `git`, [`ghq`](https://github.com/x-motemen/ghq), and an authenticated [`gh`](https://cli.github.com)

jarvis finds repositories with `ghq` and never clones them. Clone each repository that you name in a request before you use it.

## Install

```sh
go install github.com/monochromegane/jarvis/cmd/jarvis@latest
jarvis init
jarvis up
```

`jarvis init` creates `$JARVIS_HOME` (default `~/jarvis`) and installs the inbox and the default profiles. It asks Claude to trust the folder once. `jarvis up` opens a Rex session named `JARVIS`. The session runs the inbox Claude above and jarvisd below.

The hooks run `jarvis` from the `PATH` of the Rex server. Install it in a directory on that `PATH`.

After a reboot, run `jarvis up` again. When jarvisd starts, it reopens each active task whose Rex session is gone, with the same windows, and resumes each agent's conversation. A task whose session you close while jarvisd runs is done and stays closed.

## Use

Ask in the inbox. For example:

- "In owner/api and owner/infra, add a health check endpoint and deploy it."
- "Review owner/api#123."

The inbox registers the request and returns its task ID. Go to the new Rex session to talk to the task's agent.

From a shell or an agent, use the CLI directly:

```
jarvis task new [--title T] [--kind dev|review|research] [--ref [HOST/]OWNER/REPO]... [--profile P] [REQUEST]
jarvis task ls
jarvis task clean [--force] [--done] [TASK...]
jarvis ws new [--task T] --worktree [HOST/]OWNER/REPO --branch NAME
jarvis ws new [--task T] --pr [HOST/]OWNER/REPO#NUMBER
jarvis agent start [--ws W] [--fork] [--profile P] [PROMPT]
jarvis agent send AGENT MESSAGE
jarvis daemon [--pr-interval DURATION] [-- CLAUDE_ARG...]
```

HOST defaults to `github.com`. Name another host, such as a GitHub Enterprise Server, for repositories there. jarvis passes it to `gh --hostname` and looks up the clone at `HOST/OWNER/REPO` with `ghq`.

`jarvis task clean` refuses a task with uncommitted changes or commits on no remote. Pass `--force` to remove it anyway.

## Caveats

- jarvisd recreates its ledger (`$JARVIS_HOME/jarvis.db`) when the schema changes. The ledger then forgets the running tasks.
- A `deny` rule for `git push` in your own Claude settings also blocks `shepherd`. Use `ask` instead.

## License

MIT. See [LICENSE](LICENSE).
