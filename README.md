# Docker Cleaner

A Go command-line tool, `clean`, that stops and removes the Docker containers, images and volumes listed in a YAML config. It is meant for resetting a local development stack to a known clean state.

This project began in 2023 as a small personal utility, then became a portfolio project after several rounds of careful review and hardening turned it into something trustworthy. The goal is to show what a destructive tool needs in order to be safe: a plan that is shown before anything changes, exact matching by default, confirmation, no forced removals, per-call timeouts, clean Ctrl-C handling, and connecting to the same Docker daemon the `docker` CLI uses.

A run works in this order:

- **Plan** - list every container, image and volume, and select the ones the config targets. Nothing is changed.
- **Show** - print the plan, including which image tags will be kept. With `-dry-run`, stop here.
- **Confirm** - ask `[y/N]`, or accept `-yes`. Without a terminal, refuse unless `-yes` is given.
- **Execute** - stop and remove containers, then images (children first), then volumes. Never force; skip anything still in use by something the config doesn't target.
- **Summarize** - report what was removed, already gone, untagged, skipped, failed, or (after Ctrl-C) left undone, and exit with a status a script can act on.

There is no CLI framework, no dependency on the Docker CLI's own packages, and no shelling out to `docker`. The tool talks to the Docker Engine API through the official Go client, behind a nine-method interface that keeps the code easy to test.

---

## Running the project

Requires Go 1.26 or later (the module pins toolchain `go1.27.4`, which Go downloads automatically if needed) and a running Docker daemon.

```sh
go install .          # installs the "clean" binary into $(go env GOPATH)/bin
# or
go build -o clean .   # builds ./clean
```

Then:

```sh
cp example.clean.yml clean.yml   # then edit the targets
clean -dry-run                   # preview: lists what would be removed, changes nothing
clean                            # shows the plan, asks [y/N], then removes
clean -dry-run other.yml         # use another config: as the only argument, or with -config
```

Flags must come **before** the config file. `clean other.yml -dry-run` is rejected (exit 2), because Go's flag parsing would otherwise silently ignore the `-dry-run`. Giving more than one config file, or both `-config` and an argument, is rejected too.

| Flag | Default | Meaning |
|---|---|---|
| `-config PATH` | `clean.yml` | The config file to read. You can also give it as the only argument, after any flags. |
| `-dry-run` | off | Show the plan and exit without changing anything. |
| `-yes` | off | Don't ask for confirmation. **Required in scripts and cron jobs**: without a terminal, `clean` refuses to make changes unless `-yes` is given. |
| `-timeout D` | `2m` | Give up on any single Docker call that takes longer than this, e.g. `30s`, `5m`. Each call gets its own limit, so a large stack can't run out of time partway through. Must be positive. |

### Exit status

| Code | Meaning |
|---|---|
| 0 | Everything planned was removed or was already gone. Also used for a dry run, nothing to do, or a cancelled run. |
| 1 | Error: bad config, Docker unreachable, timeout, refused without `-yes`, interrupted with Ctrl-C, or some items couldn't be removed. |
| 2 | Bad command-line flags or arguments, e.g. a flag after the config file. |
| 3 | Finished, but some images or volumes were skipped because something else still uses them. |

---

## Finding the Docker daemon

`clean` finds Docker the way the `docker` CLI does:

1. `DOCKER_HOST` (with `DOCKER_TLS_VERIFY` and `DOCKER_CERT_PATH`), if set.
2. Otherwise the current Docker context: `DOCKER_CONTEXT`, or the one chosen with `docker context use` (e.g. Docker Desktop's `desktop-linux`). The Docker config directory is `$DOCKER_CONFIG` or `~/.docker`.
3. Otherwise the default socket.

Each run prints which daemon it's using, e.g.

```
Docker: unix:///Users/me/.docker/run/docker.sock (from current context "desktop-linux")
```

Two kinds of connection aren't supported, and `clean` refuses them with a clear message rather than failing in a confusing way:

- **TLS contexts:** set `DOCKER_HOST`, `DOCKER_TLS_VERIFY` and `DOCKER_CERT_PATH` instead.
- **`ssh://` hosts:** forward the remote socket instead, e.g. `ssh -NL /tmp/docker.sock:/var/run/docker.sock user@host`, then set `DOCKER_HOST=unix:///tmp/docker.sock`.

The Go client's `client.FromEnv` reads `DOCKER_HOST` but not Docker contexts. Without this lookup, a tool can connect to a different daemon than the one `docker ps` shows, which for a cleanup tool is worse than an error.

---

## Config

```yaml
containers:
  - "jobotapi"            # exact container name
  - "jobot-*"             # glob: every container starting with "jobot-"
images:
  - "jobotapi"            # every tag in the jobotapi repository (jobotapi:latest, jobotapi:1.2, ...)
  - "jobotapi:1.2"        # just this tag
  - "label:com.example.project=jobot*"   # images with this label (whole image)
volumes:
  - "jobot-db"

# Also remove the image each targeted container was created from.
# remove_container_images: true
```

### Matching rules

- **A target is an exact name** unless it uses glob wildcards: `*`, `?` or `[...]`. `*` doesn't match across `/`. Surrounding spaces are trimmed, including around the key and value of a `label:` target.
- **Containers** match on name. Docker's leading `/` is ignored.
- **Volumes** match on name.
- **Images** match on repository (`jobotapi`) or full tag (`jobotapi:1.2`). Only the matching tags are removed: if the same image is also tagged `registry.example/x:prod`, that tag and the image stay. When the last tag goes, Docker deletes the image.
- **`label:KEY=VALUE`** (images only) matches images with that label. The key must match exactly; the value may be a glob. A label match removes the whole image with all its tags. Images inherit labels from the image they're built on, so this also matches every image built from a matching one.
- **`remove_container_images: true`** also removes the image each targeted container was created from, with all its tags. It's off by default, because that may be a shared base image (such as `postgres`) that would have to be pulled again.

Unknown keys (such as a misspelt `container:`), empty targets, bad patterns and more than one YAML document are errors, so a typo can't silently match nothing, or everything.

---

## What this demonstrates

### Plan first, then act

`buildPlan` in `plan.go` is a pure function: it takes the config and Docker's three listings and returns a `Plan`, without touching Docker. The same plan is printed, confirmed, and executed, so `-dry-run` is the same code path stopped early, and what the user approves is exactly what runs. Matching, tag selection and ordering are all tested without a daemon.

### Exact matching and a strict config

The original tool matched targets with `strings.Contains`, so an empty target matched everything. Targets are now exact names with opt-in globs (`path.Match`). The config is decoded with `KnownFields(true)`, and empty targets, malformed patterns and extra YAML documents are rejected when the config loads, before Docker is contacted.

### Images: tags, labels and order

An image can have many tags, so a tag target removes only the matching tags, and the plan shows which tags (and therefore the image) will be kept. The summary reports such an image as *untagged*, not *removed*. Label targets need the explicit `label:KEY=VALUE` form. Docker refuses to delete an image that other images depend on, so images are removed children first, ordered by ancestry depth, with a guard against malformed parent cycles.

### Never force

No remove call uses `Force`. Each Docker error is classified:

- **not found** - already gone, counted as such
- **conflict** - still used by something the config doesn't target; skipped and reported, exit 3
- **anything else** - failed and reported; the run carries on with the rest

A paused container can't receive the stop signal, so it is unpaused first. If it then can't be stopped, it is paused again rather than left running. Containers are removed with `RemoveVolumes: true`, which deletes their **anonymous** volumes; named volumes are only removed if listed under `volumes:`.

### Confirmation and the command line

A real run asks `[y/N]` in a terminal. Without one (pipes, `/dev/null`, cron, CI), it refuses unless `-yes` is given, rather than treating empty input as an answer. The terminal check uses `golang.org/x/term`, because `/dev/null` is a character device but not a terminal. Arguments that Go's `flag` package would silently ignore are rejected, so a requested dry run can't be skipped by putting the flag in the wrong place.

### Per-call timeouts

`timeoutAPI` in `docker.go` wraps the client and gives every Docker call its own deadline. A hung daemon can't block a run forever, but a large stack, with a five-second stop grace period per container, can't run out of time partway through. A test calls every method through the wrapper and fails if the interface gains one the test doesn't cover.

### Ctrl-C

After confirmation, the first Ctrl-C (or SIGTERM) lets the current Docker call finish, so nothing is left half-done, then prints the summary and exits with status 1. Docker calls run under `context.WithoutCancel`, while the loop checks the cancellable context between steps. The summary lists what was left: containers stopped but not removed, and items not reached. A second Ctrl-C quits at once.

Once the command line has been accepted, output starts with a `RUN/START` line and ends with `END/RUN (exit N)`, whether the run succeeded or failed. There are no banners for `-h` or for bad flags and arguments (exit 2), nor when the process is killed: by Ctrl-C before the confirmation, or by a second Ctrl-C.

---

## Incorporating this into your project

`clean` is a standalone tool, not a library, and everything is in `package main`. The pieces most likely to be useful elsewhere are small and self-contained:

- **`dockerhost.go`** - resolve the Docker daemon from `DOCKER_HOST`, `DOCKER_CONTEXT` or the current context, the way the `docker` CLI does
- **`docker.go`** - a narrow interface over the Docker client, and a per-call timeout decorator
- **`plan.go`** - glob matching, image tag/label selection, and children-first image ordering
- **`execute.go`** - error classification (not found / conflict / other) and an interruption-aware summary

If you adapt the tool for your own stack, start with `-dry-run`, keep the defaults narrow, and review what "in use" means for your workflow before adding any form of forced removal.

---

## Running the tests

```sh
go test ./...
go vet ./...
govulncheck ./...   # go install golang.org/x/vuln/cmd/govulncheck@latest
```

The unit tests need no Docker: they use a fake Docker client that records every call and returns not-found, conflict or other errors on demand. They cover:

- config parsing and validation
- target matching, image tag and label selection, and image ordering
- Docker host and context resolution
- the full run: plan, confirmation, execution and exit status
- not-found, conflict and failure handling, including paused containers
- Ctrl-C at different points, and what's reported as left undone
- per-call timeouts

There are also integration tests that run the cleaner against a real daemon (the one the tool would use), to check what the fake can only assume: how Docker reports "not found" and "in use", paused containers, anonymous volumes and Ctrl-C. They're opt-in, and take about 10 seconds:

```sh
go test -tags integration -run Integration -v ./...
```

They only create and remove resources named `zz-cleaner-test-<random id>-*` and `zz-cleaner-keep-<random id>-*` (bystanders they check are left alone), and remove them afterwards even if a test fails. They pull `busybox:latest` if it's missing. Run them after updating the Docker client library or Docker itself.

A GitHub Actions workflow (`.github/workflows/test.yml`) runs `gofmt`, `go vet`, `go test -race -cover`, `govulncheck` and the integration tests on every push to `develop`, every Monday (to catch newly reported vulnerabilities) and on demand from the Actions tab, where the results are. Pushes to `main` aren't tested again: `main` only receives commits already tested on `develop`.

---

## Project structure

```
main.go               # Flags and wiring (run); plan, confirmation, exit codes (clean); Ctrl-C
config.go             # Load and validate clean.yml
plan.go               # Decide what to remove from Docker's listings (pure functions)
execute.go            # Stop and remove the plan; keep the summary
docker.go             # The dockerAPI interface and the per-call timeout wrapper
dockerhost.go         # Find the daemon from DOCKER_HOST or the Docker context

*_test.go             # Unit tests, using a fake Docker client
integration_test.go   # Opt-in tests against a real daemon (-tags integration)

example.clean.yml     # Commented example config
.github/workflows/    # CI: checks, unit tests, integration tests
```

---

## Tech stack

| | |
|---|---|
| Language | Go 1.26 (toolchain 1.27.4) |
| Docker client | `github.com/moby/moby/client` v0.6.3 |
| Error classification | `github.com/containerd/errdefs` |
| YAML | `go.yaml.in/yaml/v3` |
| Terminal detection | `golang.org/x/term` |
| Tests | Go `testing`, with `-race` and an opt-in integration tag |
| CI | GitHub Actions, `govulncheck` |

---

## About

Roy Watson has spent more than 30 years building systems where reliability is not optional. He programmed the propellant management system for NASA's Delta launch vehicles, built radiation detection software for Los Alamos and Sandia National Laboratories, and developed embedded vision systems for IBM's autonomous vehicle research. That background shapes how he approaches code that changes real systems: assume things will fail, decide deliberately what happens when they do, and test until the behaviour is pinned down.

He works across the stack, from back-end services and developer tooling like this one to the mobile apps that talk to them, and when performance work requires dropping into C/C++, SIMD intrinsics, or custom memory management, he does not hand it off. Recent clients include the New York Public Library, Auddia, Bechtel, and Goodyear, and his own published apps have accumulated more than 275,000 downloads across Android and iOS.

He studied Physics and Mathematics at Purdue University and is a member of Mensa International.

This project is part of a series of public examples. Most of the series covers Android and Compose Multiplatform, beginning with [Android Custom Theme](https://github.com/roywatson/android_custom_theme) and [Compose Multiplatform Custom Theme](https://github.com/roywatson/cmp_custom_theme), and including [Android BLE Tools](https://github.com/roywatson/android_ble_tools). This one moves to developer tooling: a Go command-line tool that resets a local Docker stack without touching anything it wasn't asked to.

Questions, corrections, or suggestions are welcome. Reach out through [roywatson.dev](https://www.roywatson.dev) or directly at rwatson@roywatson.com.

Available for contract and full-time engagements - [roywatson.dev](https://www.roywatson.dev)

[roywatson.dev](https://www.roywatson.dev) | [linkedin.com/in/roywatson3](https://linkedin.com/in/roywatson3) | [github.com/roywatson](https://github.com/roywatson)

This project is released under the [MIT License](LICENSE).
