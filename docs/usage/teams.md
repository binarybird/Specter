# Teams and shared work

Two examples with several agents. Their replies come from scripts, so they cost nothing. Build Specter first, as in the [quick start](quick-start.md).

## One agent or a team?

A team is not automatically better than a single agent. Start with a one-member team, which receives the same limits, permissions, workspaces, and audit as a larger one. Add members when you need parallelism, separate permissions, independent checking, or more context than one agent provides.

An early, limited prototype comparison found that the tested team did **not** find more problems than a single agent and used more uncached tokens. Specter's development therefore prioritizes making one agent work well before expanding coordination. See the [phase 0 result](../spec/10-roadmap.md#phase-0-result) for the evidence and its limitations.

## A team with a plan

This team works from a plan. Three agents gather notes at the same time, a checker rejects one of the results and approves the next, and a lead asks a question and writes the summary. Start `specterd` with its script. If it runs already, stop it with Ctrl+C first:

```console
$ ./bin/specterd dev --script examples/small-team/script.yaml
```

Then, in the second terminal:

```console
$ ./bin/specter apply -f examples/small-team/team.yaml
$ ./bin/specter run notes "A marine clock" --param audience=sailors --follow
```

See who did what, and who may message whom:

```console
$ ./bin/specter run show RUN
$ ./bin/specter task show RUN/origins
$ ./bin/specter agent transcript RUN/checker-0
$ ./bin/specter contacts RUN/lead-0
$ ./bin/specter usage RUN
$ ./bin/specter audit list --run RUN
```

A run never waits for you. A task that cannot go on is `Blocked` only while the agent that created it can help; otherwise it fails, and `run show` says why. To help blocked tasks yourself with `specter task resume RUN/TASK "text"`, set `interactive: true` in the team's spec.

## Shared work

These agents share a workspace. Three equal readers divide a folder of documents among themselves with a work log, so that nobody reads one twice. They save quotations as artifacts and record findings, a checker confirms those, and a lead writes a report. Stop `specterd` and start it with this script:

```console
$ ./bin/specterd dev --script examples/shared-work/script.yaml
```

Then, in the second terminal, create the team, put the documents in its workspace, and start a run:

```console
$ ./bin/specter apply -f examples/shared-work/team.yaml
$ ./bin/specter workspace push notes examples/shared-work/files
$ ./bin/specter run study "What does the garden need?" --follow
```

See who did what, and read the result:

```console
$ ./bin/specter run show RUN
$ ./bin/specter workspace work notes --run RUN
$ ./bin/specter workspace records notes findings --run RUN
$ ./bin/specter workspace artifacts notes --run RUN
$ ./bin/specter workspace diff notes --run RUN
$ ./bin/specter workspace cat notes /reports/summary.md --run RUN
```

A run works on its own copy. What you push reaches the runs that start after it.

## Larger examples

Specter does not depend on the kind of task. These two specs show more of it:

- [UX review team](../spec/examples/ux-review-team.yaml): visitors with browsers, an independent checker, and a lead who writes a report.
- [Feature team](../spec/examples/feature-team.yaml): research, coding, review, sandboxes, and merging of parallel changes.
