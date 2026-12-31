# Upgrading Gordon

This guide covers breaking changes and migration steps between major versions.

## Before you upgrade

If you run v3.10.0 or an earlier v3, read the sections from here down to [v3.0.0](#v300-declarative-apps-breaking). The most disruptive changes come first.

Run these checks before you switch to the new version. Replace the paths with your own.

- [ ] Look for settings that behave differently now:
  ```bash
  grep -nE 'security_profile|cpu_limit|internal|registry_allowed_ips|proxy_allowed_ips|data_dir|token_secret|secrets_backend|keep_last' ~/.config/gordon/gordon.toml
  ```
- [ ] If `security_profile = "strict"` is already set, set it to `"compat"` until you have [tested your apps](#container-security-profile-and-limits).
- [ ] If `network_isolation.internal = true`, check each [existing network](#internal-networks).
- [ ] Look for values in your manifests that may now be [refused](#stricter-app-checks):
  ```bash
  grep -nE 'cpus|path *=|aliases|network *=|entrypoint' *.toml
  ```
- [ ] Look for [shared networks](#names-on-shared-networks) and for calls between apps that use a bare service name.
- [ ] If you set `registry_allowed_ips`, [list the real client addresses](#registry-access-through-the-public-domain), also behind a local tunnel or proxy.
- [ ] Behind a CDN or reverse proxy, set `api.rate_limit.trusted_proxies`, or all its users share one [request limit](#entrypoints-and-connection-limits).
- [ ] With several `smart_tcp` or `tls_mux` entrypoints and none named `edge`, [choose which serve your hosts](#entrypoints-and-connection-limits).
- [ ] If a path in `gordon.toml` starts with `~`, [move the data written under the literal directory](#config-file-and-data-directory-resolution).
- [ ] Look for tokens with [wider scopes than intended](#tokens), and for CI jobs that share a token subject:
  ```bash
  gordon auth token list --json
  ```
- [ ] Read [Config file and data directory resolution](#config-file-and-data-directory-resolution) and [Entrypoints and connection limits](#entrypoints-and-connection-limits).

## Container security profile and limits

- `containers.security_profile = "strict"` had no effect before. It is enforced now. Any value other than `compat` or `strict` stops Gordon at startup.
- `strict` gives every app container a read-only root filesystem and only the `NET_BIND_SERVICE` capability, plus your capability grants. Volumes stay writable.
- Database backups write to `/tmp` inside the database container. Under `strict` they fail unless `/tmp` is writable there.
- To test one app: set `strict`, restart Gordon, then run `gordon apps deploy <app>` (add `--all` if the app has several services). Then check the app and its backups. Other apps keep their containers until you deploy them, or until Gordon has to rebuild one. To go back, set `compat`, restart and deploy again.
- Changes to the profile or to `containers` limits need a restart. The next deploy replaces containers that do not have the current settings.
- A CPU quota above zero and below `0.01` is refused. In `containers.cpu_limit` it stops startup. In a stored app it blocks a redeploy or a rebuild.

## Internal networks

With `network_isolation.internal = true`, Gordon now refuses to deploy or rebuild an app on an older network that is not internal. Check a network with `docker network inspect <network> --format '{{.Internal}}'` (or `podman`). `gordon daemon networks` lists the networks. Follow [Enabling internal networks](./config/network-isolation.md#enabling-internal-networks).

## Names on shared networks

On `[[network.shared]]` networks, services no longer answer to their bare service name.

- Cross-app calls by bare service name stop working after a redeploy. Use `<app>--<service>` or declare an [alias](./config/apps.md#names-on-shared-networks). Calls inside one app do not change.
- The container hostname of a service on a shared network becomes `<app>--<service>`. Take care with software that stores its hostname, such as RabbitMQ.
- Redeploy every app that joins a shared network with `gordon apps deploy <app>`. Until then, old containers keep the bare name, also after a restart.
- A name already used by another app on the network is refused at the next apply or deploy.
- Aliases on several services, duplicate network blocks, and aliases with `--` or equal to another service of the app are refused at the next apply or image change. A deploy of an already stored revision does not publish aliases of several services.

## Stricter app checks

- A volume or bind path inside the container cannot contain `:`, `,` or control characters. This also applies to stored apps: the deploy is refused and the running container stays. Change the path in the manifest and apply again.
- An app TCP interface needs an entrypoint with `protocol = "tcp"`. `smart_tcp` and `tls_mux` entrypoints are refused. An active app that uses one loses that interface's route.
- A host or port that another app's running service still uses is refused, even if that app's newest manifest no longer declares it. Deploy that app first.
- An app has at most 10,000 reservations. Public HTTP hosts, TCP ports, UDP ports and names on shared networks count. On each network the app joins, every service of the app counts once. Each service on that network counts once more, plus once per alias.
- A shared network name has at most 128 bytes.
- Gordon checks both limits at apply, also for an unchanged manifest and a dry run. Stored apps keep running and can still be deployed.
- See also [CPU quotas](#container-security-profile-and-limits), [shared network names](#names-on-shared-networks) and [installation hosts and entrypoints](#entrypoints-and-connection-limits).

## Registry access through the public domain

Gordon now serves the registry domain itself and sees the real client address. Before, these requests looked like they came from localhost.

- `server.registry_allowed_ips` now applies to clients of the public domain. It covers `/v2/` and `/auth/`, which `docker`, CI jobs and the CLI use. Add their addresses, or they get `403 Forbidden`. Behind a proxy or CDN, list the proxy in `api.rate_limit.trusted_proxies` so that Gordon sees the client.
- Rate limits now count each client separately.
- `server.registry_allowed_ips` also applies to loopback peers on the public HTTP and HTTPS entrypoints. If a local tunnel or proxy forwards registry traffic, list it in `api.rate_limit.trusted_proxies`, so that Gordon checks the forwarded client, or add its address to `server.registry_allowed_ips`. The registry port is unchanged.
- The internal credentials (`gordon auth internal`) no longer work through the public domain.
- The login challenge now points to `https://<your domain>/auth/token`.

## Config file and data directory resolution

- Gordon no longer searches the current directory for `gordon.toml`. Pass `--config <path>` if your service relied on its working directory.
- `server.data_dir` must be absolute, `~`, or start with `~/`, which now expands to the home directory. Earlier versions created a directory literally named `~` in the working directory. If Gordon finds one at startup, it stops and prints its path: stop the old process, move the data to the expected directory, then start Gordon again.
- Every path in `gordon.toml` that starts with `~/` now points to the home directory, including log and backup paths. Earlier versions wrote logs and backups under a directory literally named `~` in the working directory of the service. Before you start Gordon, move `./~/.gordon/backups` (or your configured path) from that working directory to the same path under the home directory. Gordon refuses to start while a literal backup directory is there. Old logs are not checked: move or delete them.
- An error containing `is not read: the current directory is not searched` means that `/etc/gordon` and `~/.config/gordon` hold no config, but the current directory does. Pass `--config <path>`, or move the file to one of those directories.
- `gordon auth token` commands apply the same `GORDON_*` variables and token secret source as the server. With the `unsafe` backend, `auth.token_secret` is a file name under `{data_dir}/secrets/`, never the secret itself.

## Entrypoints and connection limits

- App, external, registry, admin, and CI hosts answer only on their own entrypoint: `edge`, or the only route-capable one. Set `http_routes = true` on another entrypoint that must serve them too, for example a plain HTTP entrypoint behind a CDN. ACME HTTP-01 and HTTPS redirects need no change.
- With several `smart_tcp` or `tls_mux` entrypoints and none named `edge`, only those with `http_routes = true` serve hosts. If none opts in, startup and reload fail when `server.ci_domain` is set, or when authentication is enabled and `server.registry_domain` (or `server.gordon_domain`) is set. Name one entrypoint `edge` or set `http_routes = true`.
- If Gordon starts without an entrypoint for HTTP hosts (no `smart_tcp` or `tls_mux` entrypoint, or several with none chosen as above), app HTTP hosts are not routed and apps with a public HTTP host are refused. TCP and UDP routes keep working.
- One source address can hold 256 TCP connections and 1024 UDP sessions per entrypoint. Private peers and the networks in `api.rate_limit.trusted_proxies` and `server.proxy_allowed_ips` are exempt. Add other proxies to `traffic.source_limit_exempt`. See [Limits per Source](./config/traffic.md#limits-per-source).
- One client address can have 500 requests in progress on the public proxy (`429` above), and one host 8000 (`503` above). With a lower `server.max_concurrent_connections`, the client limit is 5% of it, at least 50 and at most the host limit and the total. Raise `server.max_concurrent_requests_per_client` for large offices behind one address, and both limits for apps with many event streams or WebSockets. Behind a CDN, set `api.rate_limit.trusted_proxies`. See [Request Limits](./config/server.md#request-limits).
- `server.proxy_allowed_ips` also restricts app and external-route hosts over HTTPS. If you set it, add the networks of clients that connect directly over HTTPS (for example `100.64.0.0/10`) before you upgrade, or those clients get `403 Forbidden`.
- An app that uses a host or an entrypoint owned by the installation config is refused at apply and deploy. If it is already active, only that interface loses its route.
- External routes reach public addresses only. Carrier-grade NAT addresses (`100.64.0.0/10`, used by Tailscale) are refused too. See [Allowed Targets](./config/external-routes.md#allowed-targets).

## Tokens

- Gordon keeps one token per subject. A token that you replace now stops working within a few seconds. With the `pass` backend, the old one stayed valid until restart. Use a new subject per CI job.
- Older versions could widen a scope: `repository:myapp:pull,push` also gave `push` on every repository (`repository:*:push`). Existing tokens keep that scope. Check with `gordon auth token list --json`, then revoke and generate again.
- `gordon auth token generate` refuses unknown scopes, and a `*` after an admin scope.
- `gordon auth token revoke <id>` fails if the store has no token with that ID.
- `gordon auth token list` and `gordon auth token revoke --all` fail when a token cannot be read or revoked. Some tokens may still be valid.
- `gordon auth token` commands now need `auth.secrets_backend` to be set, and use the same token secret as the server. See [Config file and data directory resolution](#config-file-and-data-directory-resolution).
- CI OIDC: an issuer key that is older than one hour is checked with the issuer again before use. After a successful refresh, a withdrawn key is refused. When the issuer cannot be reached, cached keys stay usable for up to 24 hours after their last successful fetch.

## Local-only registry credentials

With `auth.enabled = false`, the registry requires the internal credentials of the instance, even from loopback. Before you push, run `gordon auth internal` and log in with `docker login localhost:5000`. The credentials change at each start.

## CLI and CI jobs

- A token from `GORDON_TOKEN` or `--token-file` is no longer sent to every saved remote. If several remotes are saved, none is active and Gordon has to guess the target, the command fails. Add `--remote <name>` or set `GORDON_REMOTE`.
- The CLI and `gordon images push` no longer follow a redirect to another host, port or scheme. Only `http` to `https` on the same host is allowed. Set the remote to its final URL.
- Changing the URL of a saved remote, or removing the remote, deletes its token from `pass`. Log in again with `gordon auth login --remote <name> --token-file <path>`.
- `gordon apps logs` and `gordon daemon logs` remove terminal control sequences, including colors.
- An error of a remote server is shown without terminal control characters.
- `gordon ca export` refuses a remote response with anything beside the one certificate.
- `gordon ca install` prints the certificate name, data directory and fingerprint on stderr.
- `gordon daemon reload` names the changed settings that need a restart. The admin API returns them in `restart_required`. Reload no longer waits for open connections. See [Requires restart](./config/index.md#requires-restart).
- Gordon keeps the last 200 finished operations of each app. An older request key starts a new operation. For late set-image retries, send `--expected-revision` (`expected_revision` in the API).
- The PID file and the internal credentials are only in `$XDG_RUNTIME_DIR/gordon` or `~/.gordon/run`. There is no fallback to `/tmp` or `~/.gordon/gordon.pid`. Update scripts that read them.
- If a `gordon.toml` in a search directory cannot be read, Gordon fails. It does not use the next one.

## Registry limits

- At most 100 unfinished uploads per repository and 1000 in total are kept. More uploads get `429` until one finishes or is canceled. An unfinished upload becomes eligible for cleanup after 24 hours without activity. Capacity returns once cleanup removes it.
- Writing to, or finishing, an upload that another request is still writing gets `409`.
- Only these manifest types are accepted: Docker manifest v2 and manifest list v2, OCI image manifest and image index. Others get `400 MANIFEST_INVALID`. One manifest can refer to at most 10000 blobs and 10000 child manifests.
- A manifest push whose `Content-Type` differs from the `mediaType` in the document gets `400 MANIFEST_INVALID`. Without a `mediaType`, a document with `manifests` needs an index type, and other documents need an image manifest type.
- Some names are reserved: a repository path part `manifests` or `tags.json` after the first part (`400 NAME_INVALID`), and tags ending in `.contenttype`.
- A repository with an unreadable inventory does not stop the cleanup of tags in other repositories.
- An image index child that does not exist is treated as absent. Run `gordon images prune --dry-run` before the first prune after the upgrade.
- A tag that is stored on disk but missing from the tags index stops the deletion of layers until you push it again. The prune report names the tag.

## Backup errors

A backup job whose command fails has a short, fixed `error`, and the command output is in a new `diagnostics` field. Other failures return their own message in `error`. The admin API returns `diagnostics` only to tokens with `admin:logs:read`. Add that scope if a job or a script needs the output.

## Logs and smaller changes

- The access log now records requests from localhost. `exclude_health_checks` skips only requests made on the host itself with a `Gordon-HealthCheck/` User-Agent, never a request that carries a forwarding header or comes from a trusted proxy.
- A request that is aborted before any response is logged with status `499`.
- Long values in logs are cut. An `X-Request-ID` longer than 128 characters, or with spaces or non-ASCII characters, is replaced.
- Log reads return at most 10000 lines, 8 MiB in total and 64 KiB per line.
- When an OpenTelemetry collector is slow, Gordon drops log records above a fixed memory limit.
- A request refused by the per-IP rate limit no longer uses the global limit.
- With DNS-01, a host whose zone cannot be read no longer blocks certificates for the other hosts.
- After a restart, Gordon routes an app only once it has checked the app's current container ports; see [Startup Recovery](./cli/serve.md#startup-recovery).
- A negative `images.prune.keep_last` stops Gordon at startup, even when scheduled pruning is disabled. A reload refuses it too.
- A new `images.prune.keep_last` value applies at the next scheduled prune after a reload. It does not need a restart.

## Post-quantum internal CA

New installations create an ML-DSA-65 internal CA. An existing ECDSA P-256 root keeps working after the upgrade and does not change by itself. To replace it, follow [`gordon ca rotate`](./cli/ca.md#gordon-ca-rotate): every device must then trust the new root and support ML-DSA over TLS 1.3. Public ACME and static certificates are not affected.

Gordon v3.10.0 and earlier cannot read an ML-DSA CA. Follow [Downgrade Gordon](./cli/ca.md#downgrade-gordon) before going back to one of them.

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
- The `gordon auth login` command has no interactive password prompt any more. Pass a token with `--token-file <path>`; without it, the command verifies the stored token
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
   gordon auth login --token-file <path>
   # or
   gordon remotes set-token prod --token-file <path>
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
