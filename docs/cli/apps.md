# Apps Commands

Validate, persist, inspect, and operate applications.

All mutations are executed by the daemon. Owner/stored-token commands use
the admin API; OIDC set-image uses the restricted CI host.
Without a reachable daemon the commands fail with `daemon-unavailable`
instead of writing locally. Mutations are idempotent: every request carries a
client-generated key, and the daemon binds that key to the exact request.
Repeating a key replays the recorded result; reusing it for a different request
is refused. Gordon keeps the last 200 finished operations of each app, and an
older key starts a new operation. For a late set-image retry, send
`--expected-revision` so that it cannot deploy an old image again. An interrupted operation is never executed twice, so an ambiguous
outcome is re-queried by key before any retry (never retry under a fresh
key). Unknown apps are reported as `app not found` and create no state.

## Local and remote targets

With no `--remote`/`GORDON_REMOTE` selected, commands discover the daemon's
owner-only administration socket. The CLI checks `$XDG_RUNTIME_DIR/gordon/admin.sock`
when set, then `/run/user/<uid>/gordon/admin.sock`, then `~/.gordon/run/admin.sock`.
It accepts only a safe owner-owned socket. This works with `auth.enabled=false`:
the socket carries no bearer token and grants the `local-owner` principal only
app administration and app log reads. An explicit remote is authoritative and
never falls back to the socket.
See [Local-only Mode](../config/auth.md#local-only-mode).

## gordon apps

### Subcommands

| Subcommand | Description |
|------------|-------------|
| `apply` | Validate and persist an app manifest |
| `operations` | Inspect app operation journals |
| `list` | List applications |
| `show` | Show desired and active state for an app |
| `diff` | Show the normalized desired-vs-active diff |
| `secrets` | Manage app secret values |
| `deploy` | Activate an app revision |
| `set-image` | Set one service's image and deploy it |
| `restart` | Restart an app from pinned digests |
| `stop` | Stop an app (preserves all data) |
| `start` | Start a stopped app from active state |
| `remove` | Remove app workloads (volumes and secrets are retained) |
| `status` | Show effective vs observed state for an app |
| `logs` | Show logs for an app service |

---

## gordon apps apply

```bash
gordon apps apply --file blog.toml [--dry-run] [--deploy] [--yes] [--json]
```

Validates a manifest file and persists it as desired state (or dry-runs).
With `--deploy`, chains exactly the accepted revision into a deploy after
persistence succeeds; the two outcomes are reported separately because a
deploy may fail after the apply succeeded.

When the daemon accepts the deploy asynchronously (HTTP 202), the command
reuses the same by-key watch as `gordon apps deploy`: it polls the
operation journal until terminal, prints progress only when the operation
or step state changes, and never reissues the deploy. A terminal
`partial`/`failed` deploy exits nonzero while still reporting the
successful apply. Ctrl-C stops only local polling: the daemon-side
operation keeps running and the command prints how to resume it.

With `--json`, stdout carries exactly one final combined document after the
deploy reaches a terminal state:

```json
{
  "apply": { "app": "blog", "resulting_revision": "rev-b", "pending": true },
  "deploy": { "op": "op-1", "app": "blog", "status": "success", "outcome": "success" }
}
```

No initial running document is emitted, and progress, transient warnings,
and Ctrl-C resume guidance go to stderr.

`--dry-run` and `--deploy` cannot be combined.

### Images set by set-image

`gordon apps set-image` changes a service image on the server only. When the
manifest still names another image for that service, applying it would
restore the file value. The daemon refuses that apply (HTTP 409,
`set-image-revert`) unless the caller confirms it:

```text
Warning: the manifest would revert 1 set-image change(s):
  service: web
    server: registry.example.com/web@sha256:3f1c…  (set-image, rev-2 by oidc:https://ci.example.com#repo at 2026-10-20T09:30:00Z)
    file: registry.example.com/web@sha256:9ab2…
  Applying restores the file value in desired state; the next deploy runs it.
Continue? [y/N]
```

- On a terminal, `y` retries the apply once against the same desired
  revision; anything else, including end of input, keeps the server image.
  The warning and the prompt go to stderr.
- Without a terminal, or after `n`, the command exits nonzero and prints the
  lines to paste into the manifest to keep the server image:

  ```toml
  [services.web]
  image = "registry.example.com/web@sha256:3f1c…"
  ```

- `--yes` restores the file images without asking (for scripts).
- `--dry-run` shows the same warning and paste lines, without a prompt.
- `--json` never prompts. On a refusal stdout carries the 409 body:

```json
{
  "error": "set-image-revert",
  "desired_revision": "rev-2",
  "set_image_reverts": [
    {
      "service": "web",
      "server_image": "registry.example.com/web@sha256:3f1c…",
      "file_image": "registry.example.com/web@sha256:9ab2…",
      "revision": "rev-2",
      "principal": "oidc:https://ci.example.com#repo",
      "changed_at": "2026-10-20T09:30:00Z"
    }
  ]
}
```

Apply and dry-run responses list the same entries in `set_image_reverts`
when the apply replaces (or would replace) set-image images.

### Flags

| Flag | Description |
|------|-------------|
| `--file` | Path to the app manifest file (required) |
| `--dry-run` | Validate without persisting |
| `--deploy` | Deploy the accepted revision after applying |
| `--yes` | Restore file images over set-image changes without asking |
| `--json` | Output as JSON |

---

## gordon apps list

```bash
gordon apps list [--json]
```

Lists applications with one row per app. States are `applied` when no revision is active, `pending` when desired state awaits activation, `stopped` when stopped intent is set, and otherwise `active`. A non-success last operation is appended to `active` in parentheses.

---

## gordon apps show

```bash
gordon apps show APP [--json]
```

Shows desired revision and acceptance status, pending state, per-service
effective revision, container, digest, and `single-writer` mark (see
[apps status](#gordon-apps-status)), the resources the
app owns (volumes, secret paths, image references — never secret values),
stopped intent, and the last operation with its outcome.

---

## gordon apps operations show

```bash
gordon apps operations show APP --key KEY [--json]
```

Recovers one operation journal entry by its client-generated request key.
`--key` is required. Use it to re-query an ambiguous mutation outcome before
retrying: repeating the same key replays the recorded result, while a key
reused for a different request is refused. Only the last 200 finished operations
of an app are kept. For a late set-image retry, use
[`expected_revision`](../deployment/generic-ci.md#http-results-and-retries).

### Flags

| Flag | Description |
|------|-------------|
| `--key` | Request key (required) |
| `--json` | Output as JSON |

---

## gordon apps operations watch

```bash
gordon apps operations watch APP --key KEY [--json]
```

Polls the operation journal by request key until the operation reaches a
terminal state, then renders the terminal journal. It never reissues the
mutation, so it is the safe way to resume after an interrupted deploy or to
follow an operation started elsewhere. Progress is printed only when the
operation or step state changes; unchanged polls are not repeated.

Exit status is nonzero for terminal `partial`/`failed` outcomes and for an
interrupted watch. Ctrl-C stops only local polling: the daemon-side
operation is not cancelled and keeps running, and the command prints the
command to resume. With `--json`, stdout carries exactly one final document
and progress goes to stderr.

### Flags

| Flag | Description |
|------|-------------|
| `--key` | Request key (required) |
| `--json` | Output as JSON |

---

## gordon apps diff

```bash
gordon apps diff APP [--file blog.toml] [--json]
```

Shows the normalized desired-vs-active diff (`added`, `removed`, `changed`).

With `--file`, previews what applying that manifest would change (a dry-run
apply, nothing is persisted). The manifest must declare `APP`. Output matches
`apps apply --dry-run`: each path is marked `changed in your file` or
`changed on the server (set-image, REV)`, followed by the
[set-image warning](#images-set-by-set-image) and paste lines. `--json`
prints the dry-run apply response, including `set_image_reverts`.

```text
Validated (dry-run) blog
changed: service/web/image  (changed on the server (set-image, rev-2))
changed: env/MODE  (changed in your file)
```

| Flag | Description |
|------|-------------|
| `--file` | Preview applying this manifest file |
| `--json` | Output as JSON |

---

## gordon apps secrets

Values are accepted via `KEY=VALUE` arguments (discouraged: shell history) or
stdin. Names must already exist in desired or active state. Only key names are
ever echoed back — never values. Secrets are service-scoped: `--service` is
required for `set` and `delete`, and optional for `list` where it filters to
one service.

### gordon apps secrets list

```bash
gordon apps secrets list APP [--service SVC] [--json]
```

Lists registration metadata for an app's secrets — service, key, name, source,
and presence — never secret values. `--service` filters to one service.

#### Flags

| Flag | Description |
|------|-------------|
| `--service` | Filter by service |
| `--json` | Output as JSON |

#### JSON Output

```json
[
  {"service": "web", "key": "DATABASE_URL", "name": "app_database_url", "source": "desired", "presence": "unknown"}
]
```

### gordon apps secrets set

```bash
gordon apps secrets set APP --service SVC KEY=VALUE… [--json]
gordon apps secrets set APP --service SVC --stdin [--json]
gordon apps secrets set APP --service SVC --stdin --key KEY [--json]
```

Reads values in one of three ways:

- `KEY=VALUE` arguments: the value must be a single line of 1–65536 bytes.
- `--stdin`: reads `KEY=VALUE` lines; blank and whitespace-only lines are
  ignored and every non-blank value byte is preserved.
- `--stdin --key KEY`: reads one raw value for `KEY`; a single trailing newline
  is stripped and the value must still be a single non-empty line.

`--key` requires `--stdin` and cannot be combined with `KEY=VALUE` arguments.
An empty value is rejected, so `KEY=` is invalid.

The service and its secret keys must be declared in the manifest and applied
first: `gordon apps apply` → `gordon apps secrets set` → `gordon apps deploy`.

Running containers keep the values they were created with. Apply new values
with `gordon apps deploy APP --service SVC`: deploy sees the changed secret and
recreates the service. `restart` does not apply new values.

#### Flags

| Flag | Description |
|------|-------------|
| `--service` | Service the secrets belong to (required) |
| `--stdin` | Read `KEY=VALUE` lines, or one raw value with `--key` |
| `--key` | Secret key for single-value stdin mode |
| `--json` | Output as JSON |

#### JSON Output

```json
{"app": "blog", "service": "web", "keys": ["DATABASE_URL"]}
```

### gordon apps secrets delete

```bash
gordon apps secrets delete APP KEY --service SVC [--json]
```

Deletes the registered value for `KEY`.

#### Flags

| Flag | Description |
|------|-------------|
| `--service` | Service the secret belongs to (required) |
| `--json` | Output as JSON |

---

## gordon apps deploy

```bash
gordon apps deploy APP [--revision REV] [--service SVC | --all] [--json]
```

Activates a revision (default: desired head). An app with several services
needs `--service NAME` (one service) or `--all` (every service); without
either, the command fails before any change and lists the services. A
single-service app needs neither. `apps apply --deploy` always deploys every
service.

| Flag | Description |
|------|-------------|
| `--revision REV` | Revision to activate (default: desired head) |
| `--service NAME` | Deploy one service only |
| `--all` | Deploy every service |
| `--json` | Output as JSON |

Deploy is the only command that applies changes. It recreates a service
when its image digest, spec, app environment, or secret values changed. A
new image behind the same tag (for example `latest`) has a new digest and is
deployed. A service already running with all of these unchanged keeps its
container and is reported `unchanged`. Services with host binds or devices
are always replaced, so bind and device policy changes apply on deploy.
A service the revision no longer declares is retired during deploy and
reported `removed`; its volumes and secrets are retained.

Fail-fast across services:
the first failure stops the deploy, successful services are preserved,
later services stay unchanged.

When the daemon accepts the deploy and runs the two phases in the
background (HTTP 202), the command polls the operation journal by key until
it is terminal and prints concise progress only when the operation or step
state changes. It never reissues the mutation. In `--json` mode stdout
carries one final document and progress goes to stderr. Ctrl-C stops only
local polling (the daemon-side operation keeps running) and prints the
`gordon apps operations watch` command to resume. Exit 0 means success; a
refusal or an unsuccessful outcome exits 1.

---

## gordon apps set-image

```bash
gordon apps set-image APP --service SVC --image REPO@sha256:DIGEST [--expected-revision REV] [--no-wait] [--json]
```

Runs exactly one image digest from this installation's registry in one
service. The daemon creates a desired revision whose only change is that
service image and deploys that service. Other services keep running and keep
their provenance.

- `--image` must be pinned by digest: `REPO@sha256:<64 hex>`, optionally
  prefixed with this installation's registry, management, CI, or legacy
  registry host. Tags and other registries are refused.
- The manifest must already be in the registry (`gordon images push`).
- The app must be running and its other services must match desired state.
- Over the local admin socket the owner may set the image of any service. A token
  caller needs a `[[set_image_policies]]` entry with issuer `gordon` and its
  token subject.
- Setting a digest the service already runs succeeds without a change.
- A later `apps apply` of a manifest that names another image for the service
  asks before restoring it (see [Images set by set-image](#images-set-by-set-image)).
- `apps set-image` is unrelated to the `gordon images` command group.

| Flag | Description |
|------|-------------|
| `--service NAME` | Service whose image is set (required) |
| `--image REF` | Image as `REPO@sha256:DIGEST` (required) |
| `--expected-revision REV` | Refuse unless desired state is still at this revision |
| `--no-wait` | Return once the daemon accepts the operation and print its key |
| `--remote, -r` | Remote name or URL; use the CI host for OIDC |
| `--oidc-audience` | Runner ID token audience; overrides `GORDON_OIDC_AUDIENCE` |
| `--json` | Output as JSON |

The command polls the operation by key like `apps deploy` and exits 0 only
when the image change succeeds. It never retries: on a conflict (HTTP 409), for
example a concurrent apply or a changed `--expected-revision`, it exits 1.
When another operation of the app is still running (`app-busy`, with
`Retry-After`), nothing was changed: run the command again later; each run
uses a new key.
If the outcome is unknown, check it with
`gordon apps operations show APP --key KEY` before running set-image again.

### Returning Before the Deploy Ends

With `--no-wait`, the command exits 0 as soon as the daemon accepts the
operation (HTTP 202) and prints its request key. The deploy keeps running on
the daemon; stopping the CLI or the CI job never stops it. Read the outcome
later with the same identity:

```bash
gordon apps set-image blog --service web --image web@sha256:<digest> --no-wait --json >accepted.json
gordon apps operations show blog --key "$(jq -r .op accepted.json)" --json
```

In JSON mode the accepted operation is printed with `status` `running`; its
`op` is the request key. Refusals (validation, policy, `--expected-revision`,
`app-busy`) still exit 1 before returning, and a terminal answer (HTTP 200)
is reported as without the flag. Use `--no-wait` when the job runs on a
workload the deploy replaces, such as a self-hosted CI runner deployed by
Gordon.

### OIDC Mode

Use an https `--remote`, such as `https://ci.example.com`, with
`GORDON_OIDC_TOKEN`, or
`ACTIONS_ID_TOKEN_REQUEST_URL` and `ACTIONS_ID_TOKEN_REQUEST_TOKEN`.
The runner endpoint requires `--oidc-audience` or `GORDON_OIDC_AUDIENCE`;
a non-empty `GORDON_OIDC_TOKEN` takes precedence. Gordon exchanges the JWT
for a ci-access token and uses only set-image and by-key lookup routes,
without admin verification. OIDC mode refuses non-https remotes.
Without an OIDC source, the CLI uses stored-token mode. The identity needs an exact
[set-image policy](../config/set-image.md).

```bash
gordon images push web --build --remote https://ci.example.com --json >push.json
gordon apps set-image blog --service web \
  --image "$(jq -r .image push.json)" --remote https://ci.example.com --json
```

JSON mode emits one final operation document (a no-op example):

```json
{"op":"op-1","app":"blog","revision":"rev-2","status":"success","outcome":"success","services":{},"steps":[],"effective":{"converged":true,"converged_revision":"rev-2","services":{"web":"rev-2"}}}
```

`effective` is present when set-image answers with a terminal result
directly; a result reached by polling the operation omits it. Stored-token
responses also list the app's `retained` resources; OIDC responses omit them.

Stored-token callers submit to `POST /admin/apps/{app}/set-image`; OIDC
callers submit to `POST /-/ci/apps/{app}/set-image`. Both accept `service`,
`image`, and optional `expected_revision`, and require `Idempotency-Key`.

Progress goes to stderr. HTTP 202 starts polling; HTTP 200 returns a terminal
result. A 409, including an unfinished/failed replay, exits 1 without retrying.
OIDC lookup is limited to the submitting principal with a current app policy.
See [CI Deployment](../deployment/generic-ci.md#http-results-and-retries).

---

## gordon apps restart

```bash
gordon apps restart APP [--service SVC | --all] [--json]
```

Restarts the same container. Nothing is applied: new secret values, env,
image, or config need `gordon apps deploy`. Traffic is held, the
container restarts, readiness is checked, and held traffic is released to it
(see [Handover](../config/traffic.md#handover)). If the
container no longer exists, restart rebuilds it from its pinned digest. An
app with several services needs `--service NAME` or `--all`.

---

## gordon apps stop

```bash
gordon apps stop APP [--json]
```

Persists the durable stopped intent and stops exact containers.
All data (volumes, secrets) is preserved. Stopped apps stay stopped
across reboot.

---

## gordon apps start

```bash
gordon apps start APP [--json]
```

Clears the stopped intent and ensures running from active state.

---

## gordon apps remove

```bash
gordon apps remove APP [--json]
```

Withdraws workloads. Volumes and secrets are retained as owned orphans
under the old internal UUID; removing frees the name but never implicitly
attaches retained resources to a new app reusing the name. Each withdrawn
service is reported `removed`.

There is deliberately no `purge`: destructive volume deletion requires a
separately accepted destructive-action contract.

---

## gordon apps status

```bash
gordon apps status APP [--json]
```

Shows effective vs observed state per service.

A service line ends with `single-writer` when the service has volumes or binds
(`restart_unsafe: true` in `--json`), and a legend line follows the list. The
mark is informational and needs no action. When such a service is replaced,
Gordon durably blocks boot and periodic recovery from restarting the old
container, so it can never write to the same data as its replacement. Every
service is replaced stop-before-start; see [Updates](../concepts.md#updates).
`apps show` uses the same mark.

---

## gordon apps logs

```bash
gordon apps logs APP [--service SVC] [--follow] [--tail N] [--json]
```

Streams logs for a service in the app's active deployment. The app name and
`--service` are the only accepted identity: domains and raw container IDs are
never accepted. `--service` is required when the app has several services.

While a service with volumes or bind mounts is being replaced, its old
container is already gone and the command fails with `409 Conflict: service
replacement in progress`; retry once the deployment finishes. If the last
replacement did not complete, or the container is missing for another reason,
it fails with `404 Not Found` and `gordon apps show` reports the service state.

---

## Workflow Example

```bash
# Push the image first (OCI transfer only)
gordon images push myapp --build --remote prod

# Apply the manifest that references the pushed tag
gordon apps apply --file blog.toml --remote prod

# Write secret values for registered names
gordon apps secrets set blog --service web DATABASE_URL=... --remote prod

# Deploy the accepted revision (polls 202 operations to terminal)
gordon apps deploy blog --remote prod

# Resume watching an interrupted or externally started operation
gordon apps operations watch blog --key <operation-key> --remote prod

# Inspect
gordon apps show blog --remote prod
gordon apps status blog --remote prod
```

## Related

- [CLI Overview](./index.md)
- [Images Commands](./images.md#gordon-images-push)
- [Deployment](../deployment/index.md)
