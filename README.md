# miabi-runner

Machine-side runtime for Miabi's **dedicated build & pipeline execution**. A
runner is a build machine: it dials the Miabi control plane over an outbound,
NAT-friendly WebSocket, authenticates with its registration token, and appears
online — so builds and pipelines run here instead of on the app/database hosting
nodes. A hosting node then only ever *pulls* the resulting image, never builds it.

Unlike the [node agent](https://github.com/miabi-io/agent), a runner exposes **no
Docker socket** to the control plane — it uses its own local Docker/BuildKit
daemon. The tunnel exists so the control plane can lease build jobs to it and
stream logs/status back.


## Run

Register a runner in the Miabi UI (**Settings → Runners → Add runner**, or
**Admin → Runners** for a platform-shared one) to get a one-time token, then:

```sh
docker run -d --name miabi-runner \
  -e MIABI_CONTROL_URL=https://miabi.example.com \
  -e MIABI_RUNNER_TOKEN=mbr_xxxxxxxx \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /srv/miabi/builds:/srv/miabi/builds \
  -e MIABI_RUNNER_BUILDS_DIR=/srv/miabi/builds \
  miabi/runner:latest
```

The default `docker` backend builds and runs steps against a Docker daemon, so
the container needs the **host Docker socket** bind above (this is the runner's
*own* daemon — it is never exposed to the control plane). The builds-dir volume
is mounted at the same path inside and out so the per-step `-v` mounts resolve on
the host daemon (see `MIABI_RUNNER_BUILDS_DIR` below). Using the rootless
`buildkit` backend (`-e MIABI_RUNNER_BUILDER=buildkit`) needs neither.

Or as a binary: `MIABI_CONTROL_URL=… MIABI_RUNNER_TOKEN=… ./miabi-runner`.

### CI/CD pipelines in Miabi

<p align="center">
  <img src="pipelines.png" alt="CI/CD pipelines — build, test, and deploy runs on a Miabi runner with live per-step logs" width="900"/>
</p>

## Configuration (environment)

| Variable | Required | Meaning |
|---|---|---|
| `MIABI_CONTROL_URL` | yes | Control plane base URL (falls back to `MIABI_API_URL`) |
| `MIABI_RUNNER_TOKEN` | yes | Registration token issued when the runner was added (`mbr_…`) |
| `MIABI_CA_CERT` | no | CA that signed the control plane's certificate: inline PEM, base64 PEM or a file path. The runner refuses to start if it is not a valid certificate |
| `MIABI_RUNNER_INSECURE_SKIP_VERIFY` | no | Skip TLS verification of the control plane (last resort: prefer `MIABI_CA_CERT`; default false) |
| `MIABI_RUNNER_BUILDER` | no | Build backend: `docker` (default; also runs container steps and **buildpack** builds) or `buildkit` (rootless/daemonless, Dockerfile-only, no docker.sock) |
| `MIABI_RUNNER_DEFAULT_BUILDER` | no | CNB builder image used for buildpack builds when the job supplies none (default `paketobuildpacks/builder-jammy-base`) |
| `MIABI_RUNNER_BUILDS_DIR` | no | Parent dir for per-job workspaces (checkout + build context). Default: OS temp dir. Prefer a real sized volume over `/tmp` (tmpfs/RAM or ephemeral overlay). **In a containerized docker-backend runner, put this on a host mount** (e.g. `-v /srv/miabi/builds:/srv/miabi/builds -e MIABI_RUNNER_BUILDS_DIR=/srv/miabi/builds`): the runner maps the workspace to its host path for container step `-v` mounts, and fails those steps with this hint when it is not on a mount. |
| `MIABI_RUNNER_PRUNE_AFTER` | no | Docker backend: every 6 hours, remove build cache and dangling images unused for this long (default `168h`; `0` turns it off). Images a job builds are removed when the job ends |
| `MIABI_DEV_MODE` | no | Debug logging (default false) |

## Builds

A build step turns the checked-out source into an image and pushes it to the
job's registry. Two methods, selected by the control plane (or auto-detected — a
root `Dockerfile` → Dockerfile build, otherwise buildpacks):

- **Dockerfile** — `docker build` (docker backend) or rootless BuildKit.
- **Cloud Native Buildpacks** — the bundled [`pack`](https://buildpacks.io) CLI
  (`docker` backend only; buildpacks need a Docker daemon). The builder image and
  extra buildpacks/build-env come from the job.

The job can also name a build context (a monorepo folder), a Dockerfile inside
it, a multi-stage `target` and build args. Build secrets reach BuildKit as
`--secret id=NAME,env=…`: the value travels in the build process's environment,
never on its command line, and a Dockerfile reads it with
`RUN --mount=type=secret,id=NAME`. Buildpack builds take the context but refuse
a target or secrets. Runners that support these advertise the `build-options`
feature.

### Multi-platform images

A Dockerfile build can target several platforms (a pipeline's `platforms:`), and
pushes one image whose digest names all of them; each node pulls its own. The
rootless BuildKit backend builds them with `buildctl`. The docker backend uses
`docker buildx`: the daemon's own builder when it runs the containerd image
store, otherwise a `miabi-runner` docker-container builder it creates once.
Buildpack builds produce the runner's own platform only.

Building for another architecture than the runner's needs QEMU registered on the
host, unless the Dockerfile cross-compiles on `$BUILDPLATFORM`. The build log
warns when an emulator is missing. Register them once per host:

```sh
docker run --privileged --rm tonistiigi/binfmt --install all
```

The docker-container builder does not use the daemon's `insecure-registries`
setting, and the BuildKit backend never did, so the registry must present a
certificate the runner trusts.

The runner reports its OS/arch/version and features (`multi-platform`) to the
control plane on connect (used for label/arch job scheduling, and to send a
multi-platform build only to a runner that can carry it out).



Licensed under AGPL-3.0-or-later. See [LICENSE](LICENSE).
