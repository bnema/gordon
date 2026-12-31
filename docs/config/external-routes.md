# External Routes Configuration

External routes proxy a domain to an HTTP service outside Gordon, reached at a public address.

## Configuration

```toml
[external_routes]
"service.mydomain.com" = "upstream.example.net:3000"
"status.mydomain.com" = "203.0.113.10:8080"
```

## Syntax

```toml
[external_routes]
"<domain>" = "<host>:<port>"
```

| Component | Description |
|-----------|-------------|
| `domain` | Fully qualified domain name |
| `host` | Target hostname or IP address |
| `port` | Target port number |

## Allowed Targets

The target must resolve to a public address. Gordon refuses loopback, private,
link-local, carrier-grade NAT, and other reserved ranges, and returns 404 for
the route. This prevents a DNS change at the upstream from exposing services on
the Gordon host or its internal network. The check runs on the resolved address,
and Gordon connects to that same address.

To publish a service from the host or a private network, run it as a Gordon app.

## Use Cases

Proxy to a service hosted on another public server:

```toml
[external_routes]
"legacy-api.mydomain.com" = "legacy.example.net:8080"
```

## How It Works

1. Request arrives for `service.mydomain.com`
2. Gordon checks if domain matches an external route
3. If matched, proxies directly to the configured `host:port`
4. No container lookup is performed

```
Client ─> Gordon Proxy ─> External Service
          (port 80)       (configured host:port)
```

## Limitations

- HTTP only (no HTTPS upstream)
- No health checks
- No load balancing

## Hot Reload

External routes reload automatically when the config file changes:

```bash
# Edit config
vim ~/.config/gordon/gordon.toml

# Add external route
[external_routes]
"newservice.mydomain.com" = "new.example.net:9000"

# Save - Gordon reloads automatically
```

## Related

- [App Manifest](./apps.md)
- [Configuration Overview](./index.md)
