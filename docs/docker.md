# Running the KVM web app in Docker

The `kvm` subcommand — the web server that serves the embedded noVNC
client and bridges it to a BMC — can run as a small container. The image
is `scratch`-based: it contains only the static `rd450x-console` binary,
a static busybox (for the entrypoint shell), and the entrypoint script,
~11 MB total.

## Build and run

```sh
docker build -t rd450x-console .
docker run -d --name kvm -p 6080:6080 \
  -e IPMI_HOST=10.15.203.179 -e IPMI_USER=admin \
  -e IPMI_PASSWORD='…' -e KVM_POWER=ivtp \
  rd450x-console
```

Then open <http://localhost:6080/>. `docker-compose.example.yml` in the
repo root shows the same setup as a compose service.

Multi-architecture images (amd64 + arm64) build with buildx — the Go
binary is cross-compiled via `TARGETARCH`, so no emulation is needed
for it:

```sh
docker buildx build --platform linux/amd64,linux/arm64 \
  -t rd450x-console:latest .
```

## Configuration: environment variables

The program itself takes command-line flags and knows nothing about
the container. `docker/entrypoint.sh` translates environment variables
into flags at container start:

| Variable | Flag | Meaning |
|---|---|---|
| `IPMI_HOST` | `-host` | BMC host |
| `IPMI_USER` | `-user` | BMC user |
| `IPMI_PASSWORD` | — | Read by the program directly; not translated |
| `KVM_PORT` | `-port` | KVM video port (default 7582) |
| `KVM_TLS` | `-tls` | Wrap the video socket in TLS (`true`/`false`) |
| `KVM_LISTEN` | `-listen` | Web server address (image default `0.0.0.0:6080`) |
| `KVM_NO_BROWSER` | `-no-browser` | Don't open a browser (image default `1`) |
| `KVM_JNLP` | `-jnlp` | Path to a saved JViewer `.jnlp` file to take the session from, instead of web login |
| `KVM_PROXY` | `-proxy` | Comma-separated HTTP CONNECT proxy chain used to reach the BMC |
| `KVM_SINGLEPORT` | `-singleport` | AMI single-port tunnel: `auto`, `on`, or `off` |
| `KVM_LEGACY_VALIDATE` | `-legacy-validate` | Older JViewer validation flow (`true`/`false`) |
| `KVM_POWER` | `-power` | Power control transport: `ipmi` or `ivtp` |

Rules:

- A variable that is unset or empty contributes no flag, so built-in
  defaults — and the set-vs-unset distinction `-legacy-validate`
  depends on — behave exactly as they do outside the container.
- Booleans accept the values Go's flag parser accepts (`1`, `t`,
  `true`, `0`, `f`, `false`, …).

## Overriding with arguments

Anything after the image name is appended **after** the
environment-derived flags, and Go's flag package lets the last
occurrence of a flag win — so explicit arguments override the
environment, and options with no variable can be given as arguments
directly:

```sh
docker run --rm -p 6081:6080 \
  -e IPMI_HOST=10.15.203.179 -e IPMI_USER=admin -e IPMI_PASSWORD='…' \
  rd450x-console -port 7583 -power ipmi
```

## Using a saved .jnlp instead of credentials

Mount the file read-only and point `KVM_JNLP` at it; no user/password
is needed, and the session is not logged out when the server stops (it
belongs to the browser session that produced the file):

```sh
docker run -d -p 6080:6080 \
  -v ./jviewer.jnlp:/config/jviewer.jnlp:ro \
  -e KVM_JNLP=/config/jviewer.jnlp \
  rd450x-console
```

## Publishing to GHCR

`.github/workflows/publish-ghcr.yml` builds and publishes the image to
the GitHub Container Registry whenever a `v*` tag is pushed (or on
manual dispatch from the Actions tab), using the workflow's built-in
`GITHUB_TOKEN` — no registry account or secrets to set up:

```sh
git tag v0.1.0 && git push origin v0.1.0
```

That publishes `ghcr.io/darchons/megarac-spx-console:0.1.0` and `:latest`
for linux/amd64 and linux/arm64. The workflow passes the publishing
repository as the `IMAGE_SOURCE` build arg, so the package links
itself to the repo.

One manual step after the **first** publish: the package starts out
private. In the repo's Packages tab, open `megarac-spx-console` → Package
settings → Change visibility → Public. Public images pull with no
authentication:

```sh
docker run ghcr.io/darchons/megarac-spx-console:0.1.0
```

## Notes

- The container runs as an unprivileged user (65534). It writes no
  state; no volumes are needed except the optional `.jnlp` mount.
- Never bake credentials into the image. Pass `IPMI_PASSWORD` at run
  time (`-e`, compose `environment`, or a secret).
- The entrypoint is plain busybox `sh`; there is no package manager or
  other tooling in the image, by design.
