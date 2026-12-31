# Server Commands

Commands for running and managing the Gordon server process.

## gordon serve

Start the Gordon server with registry and proxy components.

### Synopsis

```bash
gordon serve [options]
```

### Options

| Option | Short | Default | Description |
|--------|-------|---------|-------------|
| `--config` | `-c` | Auto-detected | Path to configuration file |

### Description

Starts the Gordon server, which includes:

- **Container Registry** - Receives image pushes on the registry port
- **Reverse Proxy** - Routes app hosts to recorded loopback backends
- **Event Bus** - Coordinates runtime notifications
- **Config Watcher** - Monitors configuration file for changes

### Configuration File Detection

Gordon looks for configuration in this order:

1. Path specified with `--config`
2. `/etc/gordon/gordon.toml`
3. `~/.config/gordon/gordon.toml`

The current directory is not searched. Pass `--config ./gordon.toml` to use a file there. If a file in one of these locations exists but cannot be read, Gordon fails instead of using the next one.

### First Run

Gordon does not create a config file, and the built-in defaults are not enough to start: authentication needs `auth.secrets_backend`. Before the first run, copy `gordon.toml.example` and edit it. This command replaces an existing file:

```bash
mkdir -p ~/.config/gordon
curl -fsSL --output ~/.config/gordon/gordon.toml \
  https://raw.githubusercontent.com/bnema/gordon/main/gordon.toml.example
nano ~/.config/gordon/gordon.toml
gordon serve
```

### Examples

```bash
# Basic start
gordon serve

# With custom config
gordon serve --config /path/to/gordon.toml
gordon serve -c ./my-config.toml

# With environment override
GORDON_LOGGING_LEVEL=debug gordon serve
```

### Signals

Gordon responds to these signals:

| Signal | Action |
|--------|--------|
| `SIGTERM` | Graceful shutdown |
| `SIGINT` | Graceful shutdown (Ctrl+C) |
| `SIGUSR1` | Reload installation configuration |
| `SIGUSR2` | Reserved; no app deployment action |

### Running with systemd

```bash
# Create user service
mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/gordon.service <<EOF
[Unit]
Description=Gordon Container Platform

[Service]
Type=simple
Restart=always
ExecStart=/usr/local/bin/gordon serve

[Install]
WantedBy=default.target
EOF

# Enable and start
systemctl --user daemon-reload
systemctl --user enable --now gordon
sudo loginctl enable-linger $USER
```

### Startup Sequence

1. Load configuration
2. Initialize logger
3. Create PID file
4. Connect to Docker/Podman runtime
5. Create storage directories
6. Initialize services (registry, proxy, auth)
7. Register event handlers
8. Start config file watcher; changes are held until the next step ends
9. Replace the recorded container ports of apps with the ones the engine reports now
10. Start HTTP servers and the local admin socket
11. Run best-effort startup recovery (reconcile apps intended to run from active state)

### Startup Recovery

Every start, including after a host reboot, has two steps. If the container engine does not answer at all, Gordon does not start.

Before it opens any listener, Gordon replaces the recorded container ports with the ones the engine reports now. A service whose ports cannot be read is not routed until the startup recovery or a later monitor pass verifies it. If the app state store as a whole cannot be read or written during this step, Gordon stays up but routes no app and answers app changes with `503`. It retries every 15 seconds, and the log names the cause.

One unreadable app record affects only that app, and the log names it. Gordon refuses new operations on that app. It does not route the app if its active state or stop intent is unreadable.

Once the listeners are bound, Gordon runs a best-effort recovery pass. Errors are logged, but Gordon keeps starting.

1. **Reconcile app boot state** - Gordon ensures apps intended to run are running from active state (stopped-intent apps stay stopped, pending desired revisions are never activated).
2. **Start the background monitor** - Ongoing crash recovery resumes after the startup pass.

Reload and startup recovery never activate pending desired app state, re-resolve images, or flip intent. They touch installation settings and runtime reconciliation only.

### Shutdown Sequence

1. Receive shutdown signal
2. Stop accepting new requests
3. Complete in-flight requests
4. Stop managed containers (if configured)
5. Remove PID file
6. Exit

---

## gordon version

Print the local CLI build information.

With `--remote`/`-r`, print one line for the client and one for the server, with
the remote name on the server line. Any admin token works (the version comes from
`/admin/auth/verify`). A notice follows when the versions differ. A server too old
to report its version prints `Server  unknown (server predates version reporting)`.

Without the flag, `GORDON_REMOTE` and the active remote are ignored.

### Synopsis

```bash
gordon version
gordon version --remote production
```

### Output

```
Gordon v2.0.0
Commit: abc1234
Build Date: 2024-01-15
Dirty: false
```

With `--remote`:

```
Client  Gordon v2.0.0  (abc1234, 2024-01-15)
Server  Gordon v2.0.0  (abc1234, 2024-01-15)  production
```

## Related

- [CLI Overview](./index.md)
- [Configuration Reference](../config/index.md)
