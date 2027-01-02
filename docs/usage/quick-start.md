# Quick start

This runs a team of one agent on your machine, first with scripted replies and then with a real model. You need Go 1.25 or later and Git 2.32 or later; PostgreSQL is downloaded and run for you.

These examples need no containers. Tool servers that Specter runs itself, such as a browser, also need a [rootless Docker](https://docs.docker.com/engine/security/rootless/).

## One agent

The agent's replies come from a script, so nothing is spent and you need no account with a model provider.

Build Specter and start it:

```console
$ CGO_ENABLED=0 go build -o bin/ ./cmd/...
$ ./bin/specterd dev --script examples/one-agent/script.yaml
```

Leave it running. In a second terminal, in the same folder, create the team and give it a request:

```console
$ ./bin/specter apply -f examples/one-agent/team.yaml
$ ./bin/specter run hello "Welcome a new member" --follow
```

The first line printed is the run's name, such as `hello-k3x9qa`. Use it in place of `RUN` to see what happened:

```console
$ ./bin/specter agent transcript RUN/greeter-0
$ ./bin/specter usage RUN
$ ./bin/specter audit list --run RUN
```

To watch runs live instead, use [the console](console.md).

## A real model

Without a script, `specterd` calls the providers that your endpoints name. You need an API key from your provider. Stop `specterd` and start it again:

```console
$ ./bin/specterd dev
```

Then, in the second terminal, create the team, give it your key, and start a run:

```console
$ ./bin/specter apply -f examples/first-model/team.yaml
$ ./bin/specter secret set model-provider apiKey
$ ./bin/specter run first "Explain to a child why the sea has tides" --follow
$ ./bin/specter usage RUN
```

`secret set` asks for the key and does not show it. Specter stores it encrypted, and never prints it or shows it to an agent. Each run of this team ends at 20,000 tokens. A reply that is already under way when it gets there still counts, so a run can go somewhat over.

The example uses Anthropic's API. For a provider with an OpenAI-compatible API, change these lines in `team.yaml`, with your provider's address, the model's name and the size of its context window:

```yaml
# in the ModelEndpoint
  provider: openai-compatible
  url: https://api.example.com/v1
  models:
    - {name: MODEL, contextWindow: 128000}
# in the Role
  model: {endpointRef: models, name: MODEL}
```

Everything is kept in `.specter/`. If `specterd` is stopped, or killed, during a run, start it again and the run continues.

## Next

[Teams and shared work](teams.md) has two larger examples, which also cost nothing.
