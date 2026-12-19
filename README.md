<h1 align="center">
  <img src="assets/logo.png" alt="FrostAgent Logo" width="150">
  <br>
  FrostAgent-Go
</h1>

<p align="center">
FrostAgent is an AI role-playing and agent orchestration framework written in Go. It supports multiple protocols, including OneBot, and can be integrated with instant messaging platforms.
</p>

<p align="center">
  <a href="README.md">English</a> |
  <a href="README_zh_CN.md">简体中文</a>
</p>

<p align="center">
  <a href="https://go.dev">
    <img src="https://img.shields.io/badge/Go-1.27.3+-blue.svg" alt="Go Version">
  </a>
  <a href="https://github.com/GuaiZai233/FrostAgent/actions">
    <img src="https://img.shields.io/badge/CI-Passing-brightgreen.svg" alt="CI Status">
  </a>
  <a href="LICENCE">
    <img src="https://img.shields.io/badge/License-MPL%202.0-orange.svg" alt="License">
  </a>
  <a href="https://pkg.go.dev/github.com/GuaiZai233/FrostAgent"><img src="https://pkg.go.dev/badge/github.com/GuaiZai233/FrostAgent.svg" alt="Go Reference"></a>
  <a href="https://codecov.io/gh/GuaiZai233/FrostAgent"><img src="https://codecov.io/gh/GuaiZai233/FrostAgent/branch/main/graph/badge.svg" alt="Codecov Coverage"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/GuaiZai233/FrostAgent"><img src="https://api.scorecard.dev/projects/github.com/GuaiZai233/FrostAgent/badge" alt="OpenSSF Scorecard"></a>
</p>

> [!WARNING]
> This project is currently in pre-release, and breaking changes may still occur. Please use with caution in production environments!

## Quick Start

### 1. Build the Project

This project uses the `Makefile` in the repository root to orchestrate the build process. Install Go, Node.js, pnpm and make (use Git Bash for commands on Windows) first. For local development and verification commands, see the [Development Guide](docs/development.md).

```bash
make build
```

The first build automatically installs frontend dependencies through pnpm and Go build dependencies, including `buf` and the protoc plugins.

### 2. Choose a Database

SQLite is used by default. On the first startup, FrostAgent creates `data/frostagent.db`. PostgreSQL is also supported.

Switching databases does not automatically migrate data. If migration is required, back up and restore the data manually. Only one FrostAgent process may use the same PostgreSQL database at a time.

### 3. Start the Service

```bash
go run ./cmd/app
```

For a running service with local IPC available, initialize its first management token through
frostctl. The command displays the generated token once.

```bash
frostctl bootstrap init
```

Enter that token in [Access credentials](http://localhost:11024/#/settings?tab=credentials)
before creating an instance. All HTTP management requests, including localhost, require it.

If local IPC is unavailable during the first startup, supply a random 32–4096 character
printable ASCII management token through `FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN`. It initializes
an empty SQL credential once; existing tokens take precedence. Remove the bootstrap input
after initialization. See [frostctl and upgrade guidance](docs/frostctl.md).

## Docker Deployment

Start the service, then initialize the token from inside the container:

```bash
docker compose up -d --build
docker compose exec --user 0 frostagent frostctl bootstrap init
```

Open [http://127.0.0.1:11024/#/settings?tab=credentials](http://127.0.0.1:11024/#/settings?tab=credentials) (Settings → Access credentials) and save the same token under "API / Control Plane Access Credentials".

## Adapters

### WebSocket Connection Modes

After creating an instance, configure the connection on the "Connections" page.

- **Reverse WebSocket (FrostAgent as server)**: The upstream connects to FrostAgent. Enable a reverse WebSocket client in the upstream messaging platform implementation and paste the copied OneBot URL, for example `ws://127.0.0.1:11023/instances/<instance-id>/ws/onebot`.
- **Forward WebSocket (FrostAgent as client)**: The upstream provides a WebSocket server. Enter its `ws://` or `wss://` URL and optional access token on the FrostAgent "Connections" page.

## Additional Features

### Automatic Context Compaction

Group and private conversations support background compaction. Private chats retain the latest turn alongside a rolling summary. See [context compaction](docs/context-compact.md) for configuration and session lifetime details (Chinese).

Memory is isolated by user and group scope. Group turns may recall the current sender's user memories, while all group writes belong to the current group. See [memory scopes](docs/memory-scopes.md) for access and existing-data behavior (Chinese).

### Native Scheduled Tasks

Schedule one-time or recurring OneBot notifications from the instance panel without ActionsCat. Tasks can send fixed text or run an isolated Agent with explicitly approved read-only MCP tools. See the [scheduled tasks guide](.frostagent/whitepaper/scheduled-tasks.md) (Chinese).

### Integration with ActionsCat

[ActionsCat](https://github.com/actionscat/actionscat) supports statically orchestrated automated workflows.

After connecting ActionsCat through an adapter, you can run both systems alongside each other, combining static workflow orchestration with the capabilities of AI agents.

### Integration with Alcyone

[Alcyone](https://github.com/GuaiZai233/Alcyone) is a billing system backend developed by GuaiTech. It helps track usage and calculate charges when bots operate in public settings, such as group chats, making resource consumption, including token usage, measurable.

### Integration with Code-interpreter

[Code-interpreter](https://github.com/GuaiZai233/code-interpreter) is a lightweight sandbox runtime based on [Foxerine](https://github.com/Foxerine/code-interpreter), enabling bots to execute simple Shell commands and similar operations.

## License

MPL-2.0 (see [LICENCE](LICENCE)).
