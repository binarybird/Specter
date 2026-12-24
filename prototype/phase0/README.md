# Phase 0: does a team help?

A throwaway program that answers one question before Specter is built: does a team of agents do better than one agent with the same job? It is not the start of the product. Phase 0 is finished: see the [result](../../docs/spec/10-roadmap.md#phase-0-result).

It reads a Specter YAML file and runs it in two ways:

- **team:** the plan, with one agent per member, and then the entrypoint.
- **single:** one agent with every role's prompt, rules, tools and workspace access.

Both get the same input and the same run budget. The code knows nothing about any particular task. The UX review is only the first test.

## Try it on the trial site

`trial/site` is a small website with nine deliberate problems.

You need Go, Docker, and API credentials: `ant auth login   # or set ANTHROPIC_API_KEY, ant CLI: https://platform.claude.com/docs/en/cli-sdks-libraries/cli/quickstart`

```console
$ go build -o phase0 .
$ ./phase0 serve trial/site          # in another terminal
$ ./phase0 run -max-tokens 2000000 -cases trial/cases.yaml \
    -docker-arg=--network=host -allow localhost:8099 \
    ../../docs/spec/examples/ux-review-team.yaml
```

`--network=host` lets the browser's container reach a site on your own machine. Leave it out for a site on the network.

To use another provider that accepts the Anthropic Messages format, name a file with its `ModelEndpoint` and the variable that holds its key. Every role then uses the first model in that file. For Kimi:

```console
$ ./phase0 run -endpoint trial/kimi.yaml -key-env KIMI_API_KEY -effort high ...
```

Only the named key is sent there, never an Anthropic one. `-effort` replaces the spec's effort for every role, because providers accept different values. Compare a team and a single agent on the same model only.

To run without Docker, add `-local "npx -y @playwright/mcp@latest"`. That needs Node and Chrome, and **the browser then runs on your machine with no container around it**.

## The second task: code review

This one needs no browser or Docker. It takes real Go source, plants known bugs in copies, and asks for the bugs to be found. Each case is about 200 KB of code with 8 planted bugs that still compile. Three equal reviewers share the files through the work log, and a lead checks their reports.

```console
$ git clone --depth 1 --branch v1.999.330 https://github.com/ergo-services/ergo /tmp/ergo
$ go run ./trial/codereview make -src /tmp/ergo
$ ./phase0 run -mode all -key-env KIMI_API_KEY -cases trial/codereview/cases.yaml trial/codereview/team.yaml
$ go run ./trial/codereview score runs/20260101-120000
```

`-mode all` runs the team, the same team without its work log (`team-nolog`), and the single agent. The difference between the first two shows what the log is worth.

The scorer counts planted bugs found, repeated reports, and other findings. Other findings may be real bugs in the source, so a person must judge those. A finding matches a planted bug if it names the same file and is within 10 lines, or within 40 lines in the same function.

## Use your own site

1. In a copy of the spec, set `siteUrl` in the `TeamRun`, and list the site and every other host it loads from under `network.allow`.
2. Write at least 10 cases, in the form of `trial/cases.yaml`. A case may also name a folder of starting `files`.
3. Before the first run, write a numbered list of the problems you know about. Keep it out of the spec and the cases.

Use a staging copy. The agents click things, and little stops them (see Limits).

## Compare

```console
$ ./phase0 sheet -collection observations -skip severity=good -o sheet runs/20260101-120000
$ ./phase0 score sheet
```

`sheet` lists the findings of both in random order without saying who found what. In `sheet.csv`, fill in whether you agree with each one, and the number of the known problem it matches, if any. Look at `key.json` only when you are done. `score` then prints, for each approach, the findings, how many you agreed with, the known problems found, tokens and time. A known problem counts once per case.

If the spec has a checking step, also try `-skip confirmed=false`. It leaves out findings that the checker could not repeat.

## Limits

- **Tokens:** `-max-tokens` stops all work once that many are used, not counting cached input. `-max-cached-tokens` does the same for cached input (20,000,000 by default). Calls already in progress still finish, so it can go slightly over. Nothing tracks money, so set a spending limit with your provider too.
- **Network rules are weak.** Only addresses in tool arguments are checked. Links, redirects and page scripts are not stopped.
- **Keys:** tool servers are started without your API keys or most other environment variables.
- **Not supported:** messages between agents, tool rules, agent sandboxes, remote tool servers, secrets, spawning, recovery and audit. `phase0 check SPEC` lists what a spec uses that is ignored, or refuses the spec.
- The budget is shared, not divided. In a team, one agent can use up what the others need.
- If the model refuses a request, the task fails. There is no fallback to another model, because that would mix two models in one comparison.

Each run saves its events, records, files, images and totals under `runs/`. These can contain anything the agents saw.

## Tests

```console
$ go test -race ./...
$ PHASE0_BROWSER="npx -y @playwright/mcp@latest" go test -run Browser -v
```

The first uses a scripted model and a small fake tool server. The second runs the UX example in a real browser, still with a scripted model.
