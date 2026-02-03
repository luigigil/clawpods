# clawpods

`clawpods` is a small Go CLI that runs multiple **OpenClaw** gateway/dashboard instances on the same machine using Docker.

It creates one container per instance, mapping a custom host port to the container's default dashboard port (`18789`). Optionally, it can also expose the container's canvas host port (`18793`).

## Build

```bash
go build -o clawpods .
```

## Usage

```bash
./clawpods create
./clawpods list
./clawpods configure <name>
./clawpods delete <name>
```

The first `create` builds a local Docker image `openclaw-managed:latest` from `Dockerfile.clawpods` if needed.

The image includes Homebrew (Linuxbrew) preinstalled under `/home/linuxbrew/.linuxbrew`.
