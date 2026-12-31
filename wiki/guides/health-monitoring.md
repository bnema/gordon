# Health Monitoring with systemd

Monitor your Gordon apps and get desktop notifications when something is wrong. Uses `gordon apps list --json`, `gordon apps status APP --json`, a bash script, and a systemd user timer.

## Prerequisites

- Gordon CLI installed
- `jq`, `curl` and `notify-send` (libnotify) available
- systemd user session (most Linux desktops)

For remote instances, configure a saved remote with `gordon remotes add` and `gordon remotes use` (see [Remote CLI Management](./remote-cli.md)). The CLI uses the active remote automatically. The token needs the `admin:apps:read` scope. Store it with `gordon remotes set-token`: a `token_env` variable from your shell is not set in a systemd service.

---

## The Check Script

Create `~/.local/bin/gordon-watchdog.sh`:

```bash
#!/usr/bin/env bash
set -euo pipefail

# Optional: one "app URL" pair per public host. Gordon does not report whether
# an app answers, so only this step detects a crashed process or a lost route.
# Example: HOSTS=("blog https://blog.example.com/" "shop https://shop.example.com/")
HOSTS=()

alert() {
    notify-send -u critical -i dialog-warning "Gordon Watchdog" "$1" || echo "notify-send failed" >&2
}

fail() {
    echo "[$(date -Iseconds)] ALERT: $1"
    alert "$1"
    exit 1
}

list=$(gordon apps list --json) || fail "Cannot reach Gordon"

# One line per problem known from the list. A stopped app was stopped by the
# operator, so only a failed operation on it is reported.
found=$(jq -r '
    .[]
    | (if .last_outcome == "failed" or .last_outcome == "partial"
       then "\(.app): last operation \(.last_outcome)" else empty end),
      (if .stopped then empty
       elif (.active // "") == "" and .pending then "\(.app): applied but not deployed"
       elif .pending then "\(.app): desired state is not active (drift)"
       elif .converged | not then "\(.app): active services have not converged"
       else empty end)
' <<<"$list") || fail "Unexpected output from gordon apps list"

running=$(jq -r '.[] | select(.stopped | not) | .app' <<<"$list") ||
    fail "Unexpected output from gordon apps list"

# One call per app that should run.
while IFS= read -r app; do
    [[ -n "$app" ]] || continue
    if ! status=$(gordon apps status "$app" --json); then
        found+=$'\n'"$app: cannot read status"
        continue
    fi
    services=$(jq -r '
        if .intent.stopped then empty
        elif (.active.services // {}) == {} then "\(.app): no active service"
        else
            .app as $app
            | .active.services | to_entries[]
            | select((.value.container // "") == "")
            | "\($app)/\(.key): no container"
        end
    ' <<<"$status") || services="$app: unexpected status output"
    found+=$'\n'"$services"
done <<<"$running"

# Stopped apps are skipped here too.
for entry in ${HOSTS[@]+"${HOSTS[@]}"}; do
    read -r app url <<<"$entry"
    grep -qxF -- "$app" <<<"$running" || continue
    code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 "$url") || code=000
    if ((10#$code == 0 || 10#$code >= 400)); then
        found+=$'\n'"$app: HTTP $code from $url"
    fi
done

problems=()
while IFS= read -r line; do
    [[ -z "$line" ]] || problems+=("$line")
done <<<"$found"

if ((${#problems[@]} > 0)); then
    body=$(printf '%s\n' "${problems[@]}")
    echo "[$(date -Iseconds)] ALERT: ${#problems[@]} problem(s)"
    printf '  %s\n' "${problems[@]}"
    alert "${#problems[@]} problem(s):"$'\n'"$body"
else
    echo "[$(date -Iseconds)] OK: all apps healthy"
fi
```

Make it executable:

```bash
chmod +x ~/.local/bin/gordon-watchdog.sh
```

Test it:

```bash
~/.local/bin/gordon-watchdog.sh
# Expected: [YYYY-MM-DDThh:mm:ss+00:00] OK: all apps healthy
```

## What Gets Flagged

| Condition | Source |
|-----------|--------|
| Daemon unreachable, or the app list cannot be read | `apps list` fails |
| Last operation `failed` or `partial` | `last_outcome` |
| App applied but never deployed | `pending` without `active` |
| Desired state differs from active state | `pending` |
| Active services have not converged | `converged` |
| No active service, or a service without a container | `apps status` |
| HTTP 4xx, 5xx or no response (optional) | `curl` on `HOSTS` |

An app stopped with `gordon apps stop` is not flagged, unless its last operation failed. A deployment in progress can raise a drift alert until it finishes.

The CLI reports the containers Gordon recorded, not whether they are running, and it does not report HTTP status or routes. To detect a crashed process or a host that no longer routes to its app, fill `HOSTS` with one `"app URL"` pair per public host. Redirects are not flagged.

## systemd Timer

Two unit files go in `~/.config/systemd/user/`.

### Service unit

`gordon-watchdog.service`:

```ini
[Unit]
Description=Gordon Apps Health Check
After=network-online.target

[Service]
Type=oneshot
ExecStart=%h/.local/bin/gordon-watchdog.sh
Environment=PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin
Environment=DISPLAY=:0
Environment=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%U/bus
```

### Timer unit

`gordon-watchdog.timer`:

```ini
[Unit]
Description=Run Gordon Watchdog every 5 minutes

[Timer]
OnBootSec=1min
OnUnitActiveSec=5min
Persistent=true

[Install]
WantedBy=timers.target
```

### Enable it

```bash
systemctl --user daemon-reload
systemctl --user enable --now gordon-watchdog.timer
```

### Verify

```bash
# Timer is active
systemctl --user status gordon-watchdog.timer

# Run it manually
systemctl --user start gordon-watchdog.service

# Check logs
journalctl --user -u gordon-watchdog.service --since "1 hour ago"
```

---

## Customization

**Change the interval**: edit `OnUnitActiveSec` in the timer file. Use `1min`, `10min`, `30min`, etc.

**Log to a file**: add output redirection in the service unit:

```ini
StandardOutput=append:%h/.local/share/gordon-watchdog.log
StandardError=append:%h/.local/share/gordon-watchdog.log
```

**Send alerts elsewhere**: replace `notify-send` in the script with whatever you need. `curl` a webhook, write to a Slack channel, send an email. The `$body` variable has the list of problems, one per line.

**Stricter HTTP checks**: to flag anything other than 200, replace the HTTP condition in the script with:

```bash
if [[ "$code" != 200 ]]; then
    found+=$'\n'"$app: HTTP $code from $url"
fi
```

**Remote monitoring**: configure a saved remote with `gordon remotes add` and `gordon remotes use`. The script picks it up automatically from `~/.config/gordon/remotes.toml`.

---

## Troubleshooting

### No desktop notification

The systemd user service needs access to the D-Bus session bus and display. If notifications don't appear:

```bash
# Check your UID
id -u
# Should match the %U in the service file (usually 1000)

# Verify D-Bus socket exists
ls /run/user/$(id -u)/bus
```

On Wayland, you may also need `WAYLAND_DISPLAY` in the service environment.

### "Cannot reach Gordon" on every run

If Gordon runs as a user service, ensure it's started before the watchdog. Add to the service unit:

```ini
[Unit]
After=network-online.target gordon.service
```

### Timer not firing

```bash
systemctl --user list-timers --all | grep gordon
```

If the timer shows `n/a` for next run, re-enable it:

```bash
systemctl --user reenable gordon-watchdog.timer
systemctl --user start gordon-watchdog.timer
```
