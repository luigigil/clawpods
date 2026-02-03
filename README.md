# clawctl

`clawctl` is a small Go CLI that runs multiple **OpenClaw** gateway/dashboard instances on the same machine using Docker.

It creates one container per instance, mapping a custom host port to the container's default dashboard port (`18789`). Optionally, it can also expose the container's canvas host port (`18793`).

## Build

```bash
go build -o clawctl .
```

## Usage

```bash
./clawctl create
./clawctl list
./clawctl configure <name>
./clawctl delete <name>
```

The first `create` builds a local Docker image `openclaw-managed:latest` from `Dockerfile.openclaw` if needed.

The image includes Homebrew (Linuxbrew) preinstalled under `/home/linuxbrew/.linuxbrew`.
