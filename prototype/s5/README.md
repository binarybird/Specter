# Spike S5: sandboxes

A throwaway experiment for the [roadmap](../../docs/spec/10-roadmap.md#spikes). **Question:** do containers meet every sandbox requirement, including the proxy, while running a real browser? **Answer: yes, except that `disk` can only be enforced in memory.**

Run on 2026-12-30 with rootless Docker 29.8.2 (runc, cgroup v2), Ubuntu 26.04, Playwright MCP 0.0.88. To repeat it, point `DOCKER_HOST` at a rootless Docker and run `go test -v ./...`. The browser test opens six public sites.

## Design that was tested

- Rootless Docker, run by the user's own account, controlled through its API socket.
- A sandbox has **no network**, only its own loopback. A small static helper is mounted into any image. It starts the command, listens on `127.0.0.1:3128`, and passes connections through a mounted socket file to a proxy in the host process.
- The proxy checks the requested name, resolves it, checks every address, and connects to the address that it checked.

## Results

| Requirement | Result |
|---|---|
| Non-root, user namespace, no capabilities, no privilege gain, seccomp, read-only root | Met. User 1000 inside is an unprivileged ID outside. Mounting and new namespaces are refused |
| CPU, memory, processes | Met for memory (`OutOfMemory` can be read from the cgroup, and the sandbox goes on) and processes. For CPU, only the setting was checked, not a load |
| Disk | Met with tmpfs only: writes stop with "No space left". But tmpfs uses memory and counts toward the memory limit. Docker **silently ignored** `--storage-opt size` |
| No route to the host, other networks, metadata addresses or other sandboxes | Met: ten targets, none reached. Names do not resolve inside either |
| Only through the proxy | Met. Loopback, private and link-local addresses, IPv4 inside IPv6, number forms, and names that resolve to a private address were all refused, also with `default: allow` |
| No runtime socket | Met |
| Browser | Six common sites loaded and captured in 0.4 to 1.3 s each. Ready in 0.5 s, 340 MiB, 157 processes. Two browsers shared no cookies |

A start takes about 0.3 s, and eight at once 0.8 s.

## What the design must take from this

1. **Do not use Docker's normal network.** From it, a container reached a service on this machine through its LAN address, and the internet. Internal networks were closed, but no network at all is simpler and needs no cleaning up.
2. **A sandbox outlives a killed client.** Label each one, and remove leftovers when the host starts.
3. **A blocked site does not look like one.** The browser reports `ERR_TUNNEL_CONNECTION_FAILED` or an interrupted navigation. Specter has to add the proxy's `NetworkDenied` and host name to the tool's result.
4. **The browser server writes pages and screenshots to files.** Navigation returns only a link to the page's content; `browser_snapshot` returns the content. Files come out with `docker exec` and the helper, whatever the image holds.
5. **Mounts show their source path** inside the sandbox, without its content. Use folders whose names say nothing.
6. **Chromium's own sandbox cannot start** under these restrictions, as the spec expected, so `--no-sandbox` is needed.
7. **The machine's DNS decides too.** Here it answers `0.0.0.0` for advertising and tracking hosts, which the proxy then refuses as private. Those are not attacks and should not alarm anyone.

## Not tested

Files on disk with a hard limit, `docker stop` and restart, GPU, other machines, gVisor (not needed, since the containers passed).
