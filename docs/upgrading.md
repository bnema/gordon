# Upgrading Gordon

This guide covers breaking changes and migration steps between major versions.

## Post-quantum internal CA

New installations create an ML-DSA-65 internal CA. An existing ECDSA P-256 root keeps working after the upgrade and does not change by itself. To replace it, follow [`gordon ca rotate`](./cli/ca.md#gordon-ca-rotate): every device must then trust the new root and support ML-DSA over TLS 1.3. Public ACME and static certificates are not affected.

Gordon v3.10.0 and earlier cannot read an ML-DSA CA. Follow [Downgrade Gordon](./cli/ca.md#downgrade-gordon) before going back to one of them.

## Config file and data directory resolution

- Gordon no longer searches the current directory for `gordon.toml`. Pass `--config <path>` if your service relied on its working directory.
- `server.data_dir` must be absolute or start with `~/`, which now expands to the home directory. Earlier versions created a directory literally named `~` in the working directory. If Gordon finds one at startup, it stops and prints its path: stop the old process, move the data to the expected directory, then start Gordon again.
- Every path in `gordon.toml` that starts with `~/` now points to the home directory, including log and backup paths. Earlier versions wrote logs and backups under a directory literally named `~` in the working directory of the service. Before you start Gordon, move `./~/.gordon/backups` (or your configured path) from that working directory to the same path under the home directory. Gordon refuses to start while a literal backup directory is there. Old logs are not checked: move or delete them.
- An error saying `./gordon.toml is not read` means that `/etc/gordon` and `~/.config/gordon` hold no config, but the current directory does. Pass `--config <path>`, or move the file to one of those directories.
- `gordon auth token` commands apply the same `GORDON_*` variables and token secret source as the server. With the `unsafe` backend, `auth.token_secret` is a file name under `{data_dir}/secrets/`, never the secret itself.

## Entrypoints and connection limits

- App, external, registry, admin, and CI hosts answer only on their own entrypoint: `edge`, or the only route-capable one. Set `http_routes = true` on another entrypoint that must serve them too, for example a plain HTTP entrypoint behind a CDN. ACME HTTP-01 and HTTPS redirects need no change.
- One source address can hold 256 TCP connections and 1024 UDP sessions per entrypoint. Private peers and the networks in `api.rate_limit.trusted_proxies` and `server.proxy_allowed_ips` are exempt. Add other proxies to `traffic.source_limit_exempt`. See [Limits per Source](./config/traffic.md#limits-per-source).
- One client address can have 500 requests in progress on the public proxy (`429` above), and one host 8000 (`503` above). Raise `server.max_concurrent_requests_per_client` for large offices behind one address, and both limits for apps with many event streams or WebSockets. Behind a CDN, set `api.rate_limit.trusted_proxies`. See [Request Limits](./config/server.md#request-limits).
- `server.proxy_allowed_ips` also restricts app and external-route hosts over HTTPS. If you set it, add the networks of clients that connect directly over HTTPS (for example `100.64.0.0/10`) before you upgrade, or those clients get `403 Forbidden`.
- An app that uses a host or an entrypoint owned by the installation config is refused at apply and deploy. If it is already active, only that interface loses its route.
- External routes reach public addresses only. See [Allowed Targets](./config/external-routes.md#allowed-targets).

## Local-only registry credentials

With `auth.enabled = false`, the registry requires the internal credentials of the instance, even from loopback. Before you push, run `gordon auth internal` and log in with `docker login localhost:5000`. The credentials change at each start.

## v3.0.0: Declarative Apps (breaking)

Gordon v3 replaces route-container management with declarative apps. One standalone TOML file defines one app; `gordon apps apply` persists desired state and `gordon apps deploy` activates it. Push transfers OCI content only and never deploys.

Follow [Migrate to Gordon v3](./migrate-to-v3.md) for the complete cutover procedure, including explicit migration from domain-scoped secrets to app- and service-scoped secrets.

### Removed

- App-workload keys in `gordon.toml`: `[routes]`, `[attachments]`, `[network_groups]`, `[service_routes]`, `[auto_route]` (+ `_allowed_domains`), and `[previews]`. Gordon fails boot/reload closed with a `config-retired` diagnostic naming the fix when any of them is present — never a silent migration.
- Installation-level `[[services]]` (standalone L4 workloads) and `[[network_services]]` (L4 traffic plane) stay valid. Only their old app-workload semantics were removed; declare application workloads in standalone files instead. See [Standalone Services](./config/services.md).
- CLI: `pin`, `preview`, `attachments`, `bootstrap`, `autoroute allow`, `routes add/remove/purge`, push deploy/route inference, implicit deploys on push/reload, label/env-file inference. Removed HTTP mutation endpoints answer `410 Gone`.
- Domain secrets: `gordon secrets`, `/admin/secrets` (now `410 Gone`), the `admin:secrets:*` scopes, the `[env]` config section, and startup `.env` import into pass. Use `gordon apps secrets`. Existing `gordon/env/...` pass entries are left untouched.
- CLI layout: `gordon push` is now `gordon images push`. `status`, `logs`, `reload`, `config`, `tls status`, `traffic status`, and `networks list` moved under `gordon daemon` (`gordon daemon status`, `gordon daemon tls`, `gordon daemon traffic`, `gordon daemon networks`, …). There are no aliases.
- Scopes `admin:routes:*` and `admin:secrets:*` are replaced by `admin:apps:read` (list, show, diff, status) and `admin:apps:write` (apply, deploy, lifecycle, secrets). Regenerate CI tokens, e.g. `--scopes "push,pull,admin:apps:read,admin:apps:write"`.
- No historical rollback command: roll back by applying a manifest that references the previous tag and deploying again.

### Migrating a v3 alpha app manifest

Early v3 alpha manifests used the array-of-tables form `[[service]]` with a `name` field and `[service.*]` children. That shape is rejected with a keyed-schema diagnostic, not converted. Rewrite each service as a `[services.<name>]` table.

Before (alpha, rejected):

```toml
name = "blog"

[[service]]
name = "web"
image = "registry.example.com/blog/web:1.2.3"

[[service.http]]
host = "blog.example.com"
port = 8080
```

After (current keyed schema):

```toml
name = "blog"

[services.web]
image = "registry.example.com/blog/web:1.2.3"

[[services.web.http]]
host = "blog.example.com"
port = 8080
```

Names containing dots must be quoted: `[services."web.api"]` and `[[services."web.api".http]]`. See [App Manifest](./config/apps.md).

### Manual migration

1. Back up databases/volumes and pass entries with the existing procedures. Record original ownership and image versions. No update hook deletes volumes: unknown resources are preserved, never adopted.
2. Delete the removed keys, including `[env]`, from `gordon.toml` (installation settings only: entrypoints, TLS, limits, external routes, images policy, backups destinations stay).
3. Write one `<app>.toml` per app (see [App Manifest](./config/apps.md)): services, `[[services.<name>.http]]` hosts, `[services.<name>.secrets]` names, volumes, `[[network.shared]]`, backup declarations.
4. Migrate secret values explicitly with `gordon apps secrets set` after applying each manifest. Gordon does not copy `gordon/env/<domain>/...` entries into `gordon/apps/<uuid>/<service>/...`; follow the [v3 secrets migration procedure](./migrate-to-v3.md#2-migrate-domain-secrets).
5. `gordon apps apply --file <app>.toml`, then `gordon apps deploy <app>`.
6. Staging is an ordinary app in another file. A binary downgrade against the new app-state format is unsupported: restore the old installation/config/state and backups through an operator-approved procedure.

## Route-Domain Validation

Route keys must be plain hostnames. Use inline tables like `"app.example.com" = { image = "myapp:latest" }`. Gordon still reads legacy `http://...` route entries for backward compatibility and rewrites them on the next save. Update `[routes]`, CLI commands, and automation that reference the old values.

## v2.31.0: Unified smart TCP entrypoints

### Breaking: `server.port` / `server.tls_port` no longer define public listeners

Public application traffic is configured entrypoint-first. Migrate old HTTP/HTTPS listener settings to a smart TCP edge entrypoint.

**Before:**

```toml
[server]
port = 8088
tls_port = 8443
registry_port = 5000
gordon_domain = "gordon.example.com"
```

**After:**

```toml
[server]
registry_port = 5000
gordon_domain = "gordon.example.com"

[entrypoints.edge]
address = ":443"
protocol = "smart_tcp"
```

`edge` is the conventional route default, but it has no built-in port. `address = ":443"`, `address = ":9000"`, firewall forwarding, and container mappings such as `-p 443:9000` are deployment choices, not protocol modes. The `smart_tcp` protocol accepts TCP, sniffs HTTP/h2c/TLS, routes TLS passthrough by SNI when configured, and otherwise uses normal Gordon HTTPS fallback.

If you run rootless and cannot bind 443 directly, bind a high port and map external ports to it:

```toml
[entrypoints.edge]
address = ":9000"
protocol = "smart_tcp"
```

```bash
sudo firewall-cmd --permanent --add-forward-port=port=80:proto=tcp:toport=9000
sudo firewall-cmd --permanent --add-forward-port=port=443:proto=tcp:toport=9000
sudo firewall-cmd --reload
```

Keep `server.registry_port` for Docker/Podman push and pull traffic; it is separate from public app entrypoints.

### ACME migration notes

- DNS-01 (`cloudflare-dns-01`) does not require a special external port 80 edge.
- HTTP-01 requires an HTTP-capable `smart_tcp` entrypoint reachable on external port 80 for each hostname being validated.
- TLS-ALPN-01 is unsupported.
- Normal HTTPS fallback certificate priority is static certificates, then public ACME certificates, then Gordon's internal CA.

### Required for Cloudflare/Proxy Setups: `proxy_allowed_ips`

The internal CA's HTTP onboarding gate rejects non-localhost HTTP requests by default. If Gordon sits behind Cloudflare or another reverse proxy, add the proxy's edge IPs to `proxy_allowed_ips`:

```toml
[server]
proxy_allowed_ips = [
  "173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22",
  "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18",
  "190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22",
  "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
  "104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
]
```

Without this, all proxied HTTP traffic returns `403 Forbidden`. Remove TLS-capable entrypoints to disable the internal CA and skip this requirement.

### Breaking: `server.gordon_domain` Replaces `server.registry_domain`

Gordon now uses `server.gordon_domain` as the public registry and admin host. Migrate older configs that still set only `server.registry_domain` before restarting:

**Before:**

```toml
[server]
registry_domain = "gordon.example.com"
```

**After:**

```toml
[server]
gordon_domain = "gordon.example.com"
```

If you do not migrate, `gordon daemon status --remote ...` and `gordon apps list --remote ...` can fail with `/auth/token` `404`, and `reg-domain/v2/` or `/admin/status` can return `404`.

### Staged Registry Host Rename

If you cannot rename the Gordon registry host in one step, keep the new host in `server.gordon_domain` and list the old Gordon registry hosts in `server.legacy_registry_domains` during the cutover:

```toml
[server]
gordon_domain = "gordon.example.com"
legacy_registry_domains = [
  "registry.example.com",
  "registry.example.com:5000",
]
```

Recommended rollout:

1. Set `gordon_domain` to the new host.
2. Add every old Gordon registry host that clients still use to `legacy_registry_domains`.
3. Restart Gordon.
4. Move Docker/Podman logins, pushes, pulls, and image references to the new host.
5. Remove `legacy_registry_domains` after every client has moved.

During the transition, Gordon treats both the current and legacy hosts as its own registry for image matching and internal pulls, then saves canonical refs back to `gordon_domain`. Remote CLI and admin API traffic should use the new `gordon_domain`.

### Breaking: `gordon rollback` Renamed to `gordon pin`

If you have scripts or runbooks using `gordon rollback`, switch them to `gordon pin`:

```bash
gordon pin app.example.com
gordon pin app.example.com --tag v2.30.1
gordon pin list app.example.com
```

### Breaking-ish: `routes list` Is Inventory-Only

`gordon routes list` now shows domain/image inventory only. Detailed runtime state, HTTP probe status, and attachment status moved to `gordon routes status`.

If you have automation parsing status-like fields from `routes list`, migrate it to `routes status --json`.

### New: Public ACME TLS

Gordon can now obtain public certificates with `[tls.acme]` using either `http-01` or `cloudflare-dns-01`.

- Normal HTTPS fallback must be available on a TLS-capable entrypoint
- `http-01` needs an HTTP-capable smart TCP entrypoint reachable on external port 80 for each hostname being validated
- `cloudflare-dns-01` needs a Cloudflare token with zone-read and DNS-edit access for every zone used by HTTPS routes and does not require a special port-80 edge
- `obtain_batch_size` limits new ACME orders per reconcile pass to reduce rate-limit spikes

### New: DNS Resolver Settings for ACME DNS-01

`[dns]` controls the recursive resolvers Gordon uses to verify public DNS propagation for ACME DNS-01.

Add this if you need non-default resolvers, split-horizon-aware testing, or a slower propagation window:

```toml
[dns]
resolvers = ["1.1.1.1:53", "8.8.8.8:53"]
propagation_timeout = "5m"
polling_interval = "5s"
```

### Runtime Change: Managed Containers Use Restart Policy `always`

Newly created managed route containers now use the runtime restart policy `always`. Existing containers pick this up on redeploy/recreate.

This improves crash recovery and keeps Docker/Podman behavior aligned with Gordon's startup reconciliation.

### New: Saved Remote Inference for Targeted Commands

When you do not pass `--remote`, Gordon can now infer a saved remote for some target-based commands when exactly one configured remote matches the route, image, attachment target, or repository.

If multiple remotes match or probing fails, Gordon now stops and asks you to pass `--remote` explicitly instead of guessing.

### New: Dedicated Access Log

You can now enable `logging.access_log.*` for a dedicated HTTP access log separate from the main process log. This is useful for request auditing, GoAccess, CrowdSec, or fail2ban-style tooling.

## v2.16.0 to v2.30.0

### Breaking: Password Authentication Removed

Gordon v2.30.0 removes password-based authentication entirely. Only token-based authentication is supported.

**What changed:**

- `auth.type = "password"` is no longer accepted
- `auth.password` and `auth.password_hash` config fields are removed
- The `gordon auth password hash` CLI command is removed
- The `gordon auth login` command now requires `--token` (no more interactive password prompt)
- The `/auth/password` endpoint now returns `410 Gone`
- Long-lived tokens are no longer accepted on admin/registry endpoints — they must be exchanged for ephemeral tokens via `/auth/token`

**New features:**

- `auth.access_token_ttl` configures the lifetime of ephemeral access tokens issued by `/auth/token` (default: `"15m"`)
- `gordon auth show-token` prints the stored token for a remote
- `gordon auth logout` removes the stored token locally
- Automatic token exchange: the CLI transparently exchanges long-lived tokens for ephemeral ones before API calls
- Admin scopes (`admin:*:*`, `admin:apps:read`, `admin:apps:write`, etc.) allow fine-grained access control for remote CLI operations

**Migration steps:**

1. **Before upgrading**, generate a token on your current Gordon instance:

   ```bash
   gordon auth token generate --subject deploy --scopes "push,pull" --expiry 0
   ```

   Save this token securely. You will need it after upgrading. Admin scopes (`admin:*:*`) are only available after upgrading to v2.30.0 — regenerate your token with admin scopes after the upgrade if needed.

2. **Update remotes** to use the generated token:

   ```bash
   gordon auth login --token <token>
   # or
   gordon remotes set-token prod <token>
   ```

3. **Update your config** to remove password fields:

   **Before (v2.16.0):**

   ```toml
   [auth]
   enabled = true
   secrets_backend = "pass"
   username = "deploy"
   password_hash = "gordon/auth/password_hash"
   token_secret = "gordon/auth/token_secret"
   ```

   **After (v2.30.0):**

   ```toml
   [auth]
   enabled = true
   secrets_backend = "pass"
   token_secret = "gordon/auth/token_secret"
   access_token_ttl = "15m"
   ```

4. **Update CI/CD pipelines** to use `GORDON_TOKEN` environment variable for authentication. See the [deployment guides](./deployment/index.md).

5. **Upgrade the binary** and restart:

   ```bash
   curl -fsSL https://bnema.dev/gordon/install | bash
   systemctl --user restart gordon
   ```

6. **Verify** the server starts without errors:

   ```bash
   journalctl --user -u gordon -f
   ```

### New: Configurable Access Token TTL

Ephemeral access tokens issued by `/auth/token` now have a configurable lifetime via `auth.access_token_ttl` (default `"15m"`, maximum `"1h"`).

Tokens with a lifetime at or below `MaxAccessTokenLifetime` (1 hour) are treated as ephemeral: they skip token store validation for performance, which means they **cannot be individually revoked**. They become invalid only when they naturally expire. Shortening `auth.access_token_ttl` only reduces the exposure window; it does not enable per-token revocation. If you need explicit revocation, use a stored long-lived token instead of `/auth/token`.

```toml
[auth]
access_token_ttl = "30m"
```

### New: Admin Scopes

Tokens can now include fine-grained admin scopes for remote CLI operations:

```bash
# Full admin access
gordon auth token generate --subject admin --scopes "push,pull,admin:*:*" --expiry 0

# Read-only monitoring
gordon auth token generate --subject monitor --scopes "admin:status:read" --expiry 30d

# CI deploy with app read + write
gordon auth token generate --subject ci --scopes "push,pull,admin:apps:read,admin:apps:write" --expiry 0
```

See [Token Scopes](./config/auth.md#token-scopes) for the full list.

## v2.6.0 to v2.7.0

### Breaking: Token Secret Required

Gordon v2.7.0 requires a `token_secret` for JWT authentication. The server will not start without it configured.

**Error you'll see:**
```
Error: token_secret is required for JWT token generation; set GORDON_AUTH_TOKEN_SECRET environment variable or configure auth.token_secret
```

**Choose one of these migration options:**

#### Option A: Environment Variable (simplest)

```bash
# Generate a random secret
export GORDON_AUTH_TOKEN_SECRET="$(openssl rand -base64 32)"

# Add to your shell profile or systemd service
echo 'export GORDON_AUTH_TOKEN_SECRET="your-secret"' >> ~/.bashrc
```

For systemd services:
```bash
mkdir -p ~/.config/systemd/user/gordon.service.d
cat > ~/.config/systemd/user/gordon.service.d/token.conf << EOF
[Service]
Environment="GORDON_AUTH_TOKEN_SECRET=$(openssl rand -base64 32)"
EOF
systemctl --user daemon-reload
systemctl --user restart gordon
```

#### Option B: Config File with Pass (recommended for production)

```bash
# Generate and store secret in pass
openssl rand -base64 32 | pass insert -e gordon/auth/token_secret

# Update your gordon.toml
```

```toml
[auth]
enabled = true
secrets_backend = "pass"
token_secret = "gordon/auth/token_secret"
```

#### Option C: Config File with Unsafe Backend (development only)

```bash
# Generate secret file
mkdir -p ~/.gordon/secrets
openssl rand -base64 32 > ~/.gordon/secrets/token_secret
chmod 600 ~/.gordon/secrets/token_secret
```

```toml
[auth]
enabled = true
secrets_backend = "unsafe"
token_secret = "token_secret"
```

### Breaking: Unsafe Token Store Warning

Using `secrets_backend = "unsafe"` now logs a warning on startup:
```
WRN using unsafe secrets backend - secrets are stored in plain text
```

This is intentional to encourage secure secret storage in production. The warning can be ignored for development.

### New Features

- **Attachment secrets discovery**: `gordon secrets list <domain>` now shows secrets for attachment containers
- **Auth login command**: `gordon auth login --remote <name>` for token authentication
- **Rate limiting**: Configurable rate limits under `[api.rate_limit]`

### Security Improvements

v2.7.0 includes a comprehensive security audit with:

- JWT tokens now include "not before" (nbf) claim
- SSRF protection for external routes
- Security headers middleware
- Rate limiting on registry and token endpoints
- Command injection prevention in pass provider
- Path traversal prevention in secrets store

## v2.5.0 to v2.6.0

### Breaking: Config Restructure

The `[secrets]` and `[registry_auth]` sections were merged into `[auth]`.

**Before (v2.5.0):**
```toml
[secrets]
backend = "pass"

[registry_auth]
enabled = true
type = "password"
password_hash = "gordon/registry/password_hash"
```

**After (v2.6.0+):**
```toml
[auth]
enabled = true
secrets_backend = "pass"
password_hash = "gordon/auth/password_hash"
```

### Breaking: Auth Enabled by Default

Gordon keeps auth enabled by default. If you set `auth.enabled = false`, Gordon runs in local-only mode (`/admin/*` disabled, `/v2/*` loopback-only).

### Breaking: Secret Paths Changed

If using pass or sops, update your secret paths:
- `gordon/registry/*` → `gordon/auth/*`

## General Upgrade Process

1. **Read the changelog** for your target version
2. **Backup your config** before upgrading
3. **Test in staging** if possible
4. **Upgrade the binary**:
   ```bash
   curl -fsSL https://bnema.dev/gordon/install | bash
   ```
5. **Restart Gordon**:
   ```bash
   systemctl --user restart gordon
   ```
6. **Check logs** for any errors:
   ```bash
   gordon daemon logs
   ```

## Getting Help

- [GitHub Issues](https://github.com/bnema/gordon/issues)
- [Documentation](https://bnema.dev/gordon/docs)
