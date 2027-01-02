# The console

`specter-console` is a live, full-screen view of everything that Specter runs. It needs no model, and no run ever waits for it: opening and leaving it changes nothing.

![An open run in the console, with a message being written to one of its agents](images/run.png)

## Start it

The console is a program of its own. Build it in Specter's folder:

```sh
CGO_ENABLED=0 go build -C console -o ../bin/
```

Then start it where `specterd dev` keeps its `.specter` folder, or with `SPECTER_SERVER` and `SPECTER_TOKEN` set:

```sh
./bin/specter-console                  # everything
./bin/specter-console --project shop   # one project
```

`specter console` does the same once `bin` is on your `PATH`.

## Move around

It begins with the list of runs, newest first. The details of the selected row are on the right if the terminal has at least 90 columns.

| Key | Effect |
|---|---|
| Enter, → | Open what is selected: a run, then its agents, tasks or workspaces |
| Esc, ← | Go back |
| ↑ ↓, `j` `k`, PgUp, PgDn, `g`, `G` | Move |
| `/` | Show only rows with these words. Esc shows all again |
| `:` | Write a command |
| `@` | Write a message to an agent |
| Tab | Open the prompt for any of these. There, Tab completes and ↑ brings back what you wrote before |
| `x` | In a transcript: show long tool results in full |
| `r` | Load a list or text again that does not change by itself |
| `?` | Help |
| `q` | Leave |

![A transcript: the tools that an agent calls, and what they answer](images/transcript.png)

A transcript follows the agent. Scroll up to read in peace, and press `G` to follow again.

From a run, its workspaces show what the run sees, with changes that are not on `main` yet. `:workspaces` shows `main`.

![A report that an agent wrote, in the workspace of its run](images/report.png)

## Commands

Without a name, a command is about what is open or selected. In an open run that is the selected task or agent: `:cancel` would cancel the task, and says so before. Only `:pause` means the whole run when a task is selected, because a task cannot be paused.

| Command | Effect |
|---|---|
| `:runs`, `:projects`, `:agents [RUN]` | What is running |
| `:workspaces`, `:tools`, `:secrets`, `:usage` | What there is. Secrets show whether they have a value, never the value |
| `:audit [RUN]` | Who did what in the last day, or in a run |
| `:project [NAME]` | Show one project, or all |
| `:open RUN` | Open a run |
| `:run TEAM REQUEST` | Start a run, in the chosen project or else in `default` |
| `:pause`, `:resume` `[RUN or RUN/AGENT]` | Start nothing new, and go on |
| `:resume RUN/TASK TEXT` | Give a blocked task what it was missing |
| `:cancel [RUN or RUN/TASK]` | End it for good. Asks first |
| `:budget [RUN] tokens=2M cached=5M turns=100 time=4h` | Change these limits. Asks first |
| `@AGENT TEXT`, `@RUN/AGENT TEXT` | Tell an agent something. It does not answer |

Text without `:` or `@` is for an assistant that does not exist yet, so it is not sent anywhere. Specs, secret values and the parameters of a run are still given with the `specter` command.

## When the connection is lost

The top line says so, and what you see turns grey: it is the last that was known. The console goes on trying, and brings everything up to date once `specterd` is back. Runs are not affected.

## Write another one

The console uses only Specter's public API. [Writing an API client](api-clients.md) shows how to build your own, in any language.
