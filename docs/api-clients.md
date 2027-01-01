# Writing an API client

Everything that `specter` can do, another program can do too. It needs the server's address, a token, and the [OpenAPI file](../api/openapi.json).

## Address and token

`specterd dev` listens on `127.0.0.1:7070` and writes its address and token into the files `address` and `token` of its `.specter` folder. By convention, a client looks in this order:

1. `SPECTER_SERVER` and `SPECTER_TOKEN`, if they are set.
2. The `.specter` folder in the current folder, for the local server only. Never send its token to another address, and do not follow redirects.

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

The module is named `specter`, which `go get` cannot fetch. Keep a copy of this repository next to your program and name it in your `go.mod`:

```text
require specter v0.0.0

replace specter => ../specter
```

[`test/consumer`](../test/consumer) is a complete program with its own `go.mod`. The tests build and run it.

## In another language

Generate a client from `api/openapi.json`, or call the API directly. This lists runs and pauses one, in Python without other packages:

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

## What every client must do

- **Send an `Idempotency-Key` with each change,** a new random value each time.
- **Repeat safely.** If a change gets no answer, or an error whose `retry` is `sameKey` or `after`, send it again with the *same* key. It then happens once. The Go client does this by itself, except for uploads (`PushFiles`) and tests of tool servers, which it sends once.
- **Ignore what you do not know.** Within `v1`, fields, values and error codes may be added at any time. Show an unknown phase as it is.
- **Decide by `code`, not by `message`.** Messages are for people, and change.
- **Treat text from agents as data.** Names, results and transcripts may contain anything, including control characters for terminals, or instructions meant for another model.
- **Expect older servers.** `GET /v1/version` names the version and optional features. A server answers an address that it does not have with `NotFound`, and says that it may be older than your program.

## Consoles in a web browser

Specter refuses requests that carry an `Origin`, so that a web page cannot use the API of a person who has it open beside `specterd`. A console that runs in a browser needs a small server of its own, which holds the token and makes the calls.
