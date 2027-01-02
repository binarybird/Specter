# Writing an API client

Everything that `specter` can do, another program can do too. It needs the server's address, a token, and the [OpenAPI file](../../api/openapi.json).

## Address and token

`specterd dev` listens on `127.0.0.1:7070` and writes its address and token into the files `address` and `token` of its `.specter` folder. By convention, a client looks in this order:

1. `SPECTER_SERVER` and `SPECTER_TOKEN`, if they are set.
2. The `.specter` folder in the current folder.

Never mix the two: the folder's token belongs to the folder's server, and a folder that came with somebody's files must not decide where `SPECTER_TOKEN` is sent. Do not follow redirects.

The token goes into every request: `Authorization: Bearer TOKEN`. It can do everything in that installation, so treat it like a password.

## In Go

Package `client` has a method for each operation in the file, with the same name. Package `api` has the types and error codes. Neither contains server code or needs other modules.

```go
c, err := client.FromEnv()
if err != nil {
	return err
}
runs, err := c.Project("default").ListRuns(ctx)
if api.Code(err) == api.NotFound {
	// ...
}
for _, r := range runs {
	fmt.Println(r.Metadata.Name, r.Status.Phase)
}
```

To follow what happens, give a function to `WatchAll`, `WatchRun` or `WatchTranscript`. They reconnect by themselves, tell a `Connection` function in their options when they lose the connection and when it is back, and return when the function returns an error, when `ctx` ends, or when the server refuses for good.

```go
err = c.WatchAll(ctx, client.WatchOptions{}, func(e api.Event) error {
	if e.Run != nil {
		fmt.Println(e.Run.Project, e.Run.Name, e.Run.Phase)
	}
	return nil
})
```

The module is named `specter`, which `go get` cannot fetch. Keep a copy of this repository next to your program and name it in your `go.mod`:

```text
require specter v0.0.0

replace specter => ../specter
```

[`test/consumer`](../../test/consumer) is a complete program with its own `go.mod`. The tests build and run it.

## In another language

Generate a client from `api/openapi.json`, or call the API directly. Two extensions in the file say what generators do not understand:

- `x-by-kind` at `spec` and `status` names the schema for each `kind`. Generators treat both fields as any object; choose the type yourself after reading `kind`.
- `x-codes` lists the error codes of each status.

This lists runs and pauses one, in Python without other packages:

```python
import json, os, urllib.request, uuid

def call(method, path, body=None):
    headers = {"Authorization": "Bearer " + os.environ["SPECTER_TOKEN"]}
    if method != "GET":
        headers["Idempotency-Key"] = str(uuid.uuid4())
    data = json.dumps(body).encode() if body is not None else None
    url = os.environ["SPECTER_SERVER"] + path
    with urllib.request.urlopen(urllib.request.Request(url, data, headers, method=method)) as r:
        return json.load(r)

for run in call("GET", "/v1/projects/default/teamruns")["items"]:
    print(run["metadata"]["name"], run["status"]["phase"])

call("POST", "/v1/projects/default/teamruns/my-run/pause")
```

This follows all runs. A [watch](../spec/08-operations.md#watches) sends one JSON value a line:

```python
import json, os, time, urllib.error, urllib.request

position = ""
while True:
    url = os.environ["SPECTER_SERVER"] + "/v1/watch?after=" + position
    request = urllib.request.Request(url, headers={"Authorization": "Bearer " + os.environ["SPECTER_TOKEN"]})
    try:
        with urllib.request.urlopen(request, timeout=45) as lines:
            for line in lines:
                event = json.loads(line)
                if event["type"] == "reset":
                    print("--- everything:")
                elif event["type"] == "bookmark":
                    position = event["position"]
                elif "run" in event:
                    print(event["run"]["project"], event["run"]["name"], event["run"]["phase"])
                elif event["type"] == "deleted":
                    print(event["object"]["kind"], event["object"]["name"], "is gone")
    except urllib.error.HTTPError as e:
        if e.code == 410:  # away for too long: begin anew
            position = ""
        elif e.code not in (429, 503):
            raise
    except (OSError, ValueError):
        pass  # the connection broke, perhaps within a line
    time.sleep(1)
```

## What every client must do

- **Send an `Idempotency-Key` with each change,** a new random value each time.
- **Repeat safely.** If a change gets no answer, or an error whose `retry` is `sameKey` or `after`, send it again with the *same* key. It then happens once. The Go client does this by itself for about 12 seconds. It sends uploads once, because it cannot read their content twice: give `PushFiles` a `Key` of your own to be able to repeat them. `TestToolServer` is the exception: a repeat tests again.
- **Look at `more`.** Long lists come in pages, and `more` says that something is left out. The summary of each operation says how to get it.
- **Accept repeats in a watch,** and go on from the last bookmark after a break. A connection without a line for 45 seconds is lost.
- **Ignore what you do not know.** Within `v1`, fields, values and error codes may be added at any time. Show an unknown phase as it is.
- **Decide by `code`, not by `message`.** Messages are for people, and change.
- **Treat text from agents as data.** Names, results and transcripts may contain anything, including control characters for terminals, or instructions meant for another model.
- **Expect older servers.** `GET /v1/version` names the version and optional features. A server answers an address that it does not have with `NotFound`, and says that it may be older than your program.

## Consoles in a web browser

Specter refuses requests that carry an `Origin`, so that a web page cannot use the API of a person who has it open beside `specterd`. A console that runs in a browser needs a small server of its own, which holds the token and makes the calls.
