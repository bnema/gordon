# Network Isolation

Installation network policy for Gordon-managed networks.

## Configuration

```toml
[network_isolation]
enabled = true
network_prefix = "gordon"
internal = false
```

## Options

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `enabled` | bool | `true` | Enable Gordon-managed network policy |
| `network_prefix` | string | `"gordon"` | Prefix filter for `gordon daemon networks` |
| `internal` | bool | `false` | Create isolated Docker networks with Docker's `Internal` flag, blocking direct external egress from containers on those networks. |

Per-app isolation is declared in app files, not here: each app gets a private network automatically, and services can join named shared networks with `[[network.shared]]` (see [App Manifest](./apps.md)). Deploy adds AND removes memberships without disconnecting unrelated services. Shared networks are created/reused only within verified Gordon ownership.

## Enabling internal networks

A container engine cannot change an existing network, so `internal = true` applies only to networks created afterwards. Gordon refuses to deploy an app onto one of its older networks and names that network in the error. To migrate:

1. Stop every app attached to the network: `gordon apps stop <app>`.
2. Remove the network: `docker network rm <network>` or `podman network rm <network>`.
3. Start the apps again: `gordon apps start <app>`. Gordon creates the internal network.

Until an app is migrated, its containers keep external egress. Check a network with `docker network inspect <network> --format '{{.Internal}}'`.

> **Warning:** Docker does not publish ports from internal networks, and Gordon reaches app backends through ports published on `127.0.0.1`. On Docker, services with HTTP, TCP, or UDP interfaces are unreachable with `internal = true`. Test it with one app before migrating the others.

## Service-to-Service Networking

Every app container joins an incarnation-owned private network. Services of the same app communicate over that network and can resolve each other by service name.

Different apps are isolated by default: a container on one app network cannot reach another app's network. Cross-app communication happens only when both services declare the same `[[network.shared]]` membership, which attaches the explicitly enrolled containers to a shared network. Across apps, use `<app>--<service>` or a declared alias: bare service names do not resolve on shared networks. See [Names on Shared Networks](./apps.md#names-on-shared-networks).

Readiness helpers never join shared networks and exist only on the target app's private network.

## Inspecting Networks

View Gordon-managed networks:

```bash
gordon daemon networks
docker network ls | grep gordon
```

Inspect a network:

```bash
docker network inspect <network-name>
```

## Related

- [App Manifest](./apps.md)
- [Configuration Overview](./index.md)
