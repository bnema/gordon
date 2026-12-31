# CA Commands

Manage Gordon's internal Certificate Authority.

## gordon ca

### Subcommands

| Subcommand | Description |
|------------|-------------|
| `export` | Export the root CA certificate in PEM format |
| `info` | Show CA status (root CN, key algorithm, fingerprint, intermediate expiry) |
| `install` | Install/uninstall the root CA in system trust stores |
| `rotate` | Replace the root CA with a new ML-DSA-65 root |

All subcommands require Gordon to have TLS-capable HTTPS fallback configured on an entrypoint such as `entrypoints.edge` with `protocol = "smart_tcp"`.

### Local and remote

`export` and `info` target a remote with the same rules as other commands: `--remote`, then `GORDON_REMOTE`, then the active remote saved with `gordon remotes`. When a remote is targeted, they fetch the CA through the authenticated admin API (`GET /admin/ca`, scope `admin:status:read`). The remote answers `404` when its internal TLS is disabled.

The fetched certificate is checked locally: it must be a single self-signed CA certificate, and the displayed common name, key algorithm, and fingerprint are computed from it. If the server reports a different fingerprint, the command fails. These checks prove the certificate is well formed, not where it came from: over an `insecure_tls` or `http://` remote the response can be replaced in transit. `export` prints the fingerprint on stderr; compare it with `gordon ca info` on the Gordon host before trusting the certificate.

With no remote targeted, `export` and `info` read the local server config (`gordon.toml` in `/etc/gordon` or `~/.config/gordon`, or the file given with `--config`) and its data directory. `GORDON_*` environment variables override the config file, as they do for the server. If a variable such as `GORDON_SERVER_DATA_DIR` is set only in Gordon's service or container, set it for the `gordon ca` command too. If that config has no TLS-capable entrypoint, the error names the config file that was read.

`install` and `rotate` are local-only and work on the Gordon host. They fail when a remote is targeted.

---

## gordon ca export

Export the root CA certificate for manual trust installation on clients.

```bash
gordon ca export                  # Print PEM to stdout
gordon ca export --out ca.pem     # Write to file
gordon ca export --remote prod    # Fetch the CA from a remote Gordon
```

### Options

| Option | Description |
|--------|-------------|
| `--out` | Write certificate to file instead of stdout |

---

## gordon ca info

Show CA status information: root common name, key algorithm, SHA-256 fingerprint, and intermediate certificate expiry.

```bash
gordon ca info
gordon ca info --json
gordon ca info --remote prod
```

### Options

| Option | Description |
|--------|-------------|
| `--json` | Output as JSON |

### JSON Output

```json
{
  "root_cn": "Gordon Internal CA - 2026 ML-DSA Root",
  "key_algorithm": "ML-DSA-65",
  "fingerprint": "SHA256:AB:CD:...",
  "intermediate_expiry": "2026-07-01T12:00:00Z",
  "intermediate_ttl": "167h0m0s"
}
```

`intermediate_expiry` and `intermediate_ttl` are empty strings when the intermediate certificate cannot be read. `intermediate_ttl` is negative once it has expired.

---

## gordon ca install

Install or uninstall the root CA certificate in the system, Firefox, and Java trust stores of the **Gordon host machine**. Requires root privileges. The CA is read from the local Gordon data directory; the command never fetches it over the network.

```bash
sudo env HOME="$HOME" "$(command -v gordon)" ca install
sudo env HOME="$HOME" "$(command -v gordon)" ca install --uninstall
```

The command prints the common name, data directory, and SHA-256 fingerprint of the certificate on stderr. Compare the fingerprint with `gordon ca info`.

Run it from the account that runs Gordon. `HOME` lets the command find that account's `gordon.toml` and data directory, and `command -v` gives `sudo` the full path of the binary.

If a remote is targeted (`--remote`, `GORDON_REMOTE`, or an active remote), the command fails with:

```
ca install only works on the Gordon host; from another machine run `gordon ca export --remote <name> --out gordon-ca.pem` and install that file with your OS trust tools
```

### Options

| Option | Description |
|--------|-------------|
| `--uninstall` | Remove the CA from trust stores instead of installing |
| `--json` | Output as JSON |

> **Important:** This command is for the machine running Gordon, not for arbitrary clients. Other machines should export the certificate (`gordon ca export --remote <name> --out gordon-ca.pem`) or use one of the methods below.

---

## gordon ca rotate

Replace the root and intermediate CA with new ML-DSA-65 ones. Devices that trust the old root reject Gordon's internal certificates until the new root is installed on them. Check [Client compatibility](#client-compatibility) first.

1. If the current root was installed on this host with `gordon ca install`, remove it first. After the rotation, this command only knows the new root. Run it from the account that runs Gordon. `sudo` drops `GORDON_*` variables: if you use `GORDON_SERVER_DATA_DIR`, add it after `env`.

   ```bash
   sudo env HOME="$HOME" "$(command -v gordon)" ca install --uninstall
   ```

2. Rotate, as the user that runs Gordon, and check the data directory shown in the warning before you confirm. The command refuses to run as another user, including root through `sudo`, because Gordon could not read the new keys.

   ```bash
   gordon ca rotate
   ```

3. Restart Gordon. A running server keeps the old CA in memory.
4. Install the new root on each device. See [Client Trust Setup](#client-trust-setup).

### Options

| Option | Description |
|--------|-------------|
| `--yes` | Rotate without asking for confirmation. Skips the warning |
| `--json` | Output as JSON. Requires `--yes` |

### JSON Output

```json
{
  "root_cn": "Gordon Internal CA - 2026 ML-DSA Root",
  "key_algorithm": "ML-DSA-65",
  "fingerprint": "SHA256:AB:CD:...",
  "backup_dir": "/var/lib/gordon/pki/backup-20261223T142805.995213190Z",
  "restart_required": true
}
```

### Restore the previous CA

The previous certificates and private keys are kept in `{data_dir}/pki/backup-<timestamp>/`. To go back, stop Gordon, copy the files from that directory over the ones in `{data_dir}/pki/`, and start Gordon.

Once all devices trust the new root, remove the old root from them and delete the backup: anyone who holds its `root.key` can issue certificates that devices still trusting the old root accept.

### Downgrade Gordon

Gordon v3.10.0 and earlier cannot read an ML-DSA CA and fail to start. If `gordon ca info` shows `ECDSA P-256`, there is nothing to do. Otherwise, stop Gordon before downgrading, then:

- If a backup holds an ECDSA P-256 root, restore it as described above. `openssl x509 -in root.crt -noout -text` shows the key algorithm.
- If there is no such backup, move `{data_dir}/pki/` out of the data directory. The older version creates a new P-256 root when it starts, and you must install that root on each device.

---

## Client Trust Setup

Clients that connect directly to Gordon's HTTPS port need the root CA certificate in their trust store. Gordon provides the certificate through an onboarding page at `http://<gordon-host>/.well-known/gordon/ca`. Clients that already trust the root can also open it over HTTPS.

A browser that has already visited Gordon over HTTPS may refuse the `http://` address, because Gordon sends an HSTS header. On such a device, open `http://<gordon-ip>/.well-known/gordon/ca` instead, or copy over the file created by `gordon ca export --out gordon-ca.pem`. Always compare the fingerprint with `gordon ca info` on the Gordon host.

### Client compatibility

`gordon ca info` shows the key algorithm of the root. With an ML-DSA-65 root, clients need TLS 1.3 and ML-DSA support:

| Client | ML-DSA support |
|--------|----------------|
| Chromium-based browsers | Chrome 150 or later |
| Firefox / Zen | Set `security.tls.enable_mldsa` to `true` in `about:config` |
| curl and other OpenSSL clients | OpenSSL 3.5 or later |
| Go programs | Built with Go 1.27 or later |

Other clients fail during the TLS handshake, even with the root installed. Test one device of each kind before rotating an ECDSA P-256 root. For a host that must serve older clients, use a [static certificate](../config/server.md#custom-certificates) or a [public ACME certificate](../config/server.md#public-acme-certificates).

### Firefox / Zen (NSS certificate store)

Firefox and Zen use their own certificate store, separate from the OS.

1. With an ML-DSA-65 root, open `about:config` and set `security.tls.enable_mldsa` to `true`. Without it, Firefox reports `SSL_ERROR_NO_CYPHER_OVERLAP`.
2. Open `http://<gordon-host>/.well-known/gordon/ca.crt` — Firefox will prompt to import the certificate.
3. Compare the certificate's SHA-256 fingerprint with `gordon ca info` on the Gordon host.
4. Check **Trust this CA to identify websites** and confirm.

Alternatively, import manually: **Settings > Privacy & Security > Certificates > View Certificates > Import**.

### Linux System Trust Store

```bash
# Download the certificate
curl http://<gordon-host>/.well-known/gordon/ca.crt -o gordon-ca.pem

# Keep only the first certificate: anything else in the file would also be trusted
openssl x509 -in gordon-ca.pem -out gordon-ca-root.pem

# Compare with `gordon ca info` on the Gordon host before trusting it
openssl x509 -in gordon-ca-root.pem -noout -fingerprint -sha256

# Debian / Ubuntu
sudo cp gordon-ca-root.pem /usr/local/share/ca-certificates/gordon-ca.crt
sudo update-ca-certificates

# Fedora / RHEL
sudo cp gordon-ca-root.pem /etc/pki/ca-trust/source/anchors/gordon-ca.pem
sudo update-ca-trust
```

### Mobile Devices (iOS / Android)

Visit `http://<gordon-host>/.well-known/gordon/ca` from the device browser. The onboarding page offers:

- **iOS:** Download the `.mobileconfig` profile, then install it in **Settings > General > VPN & Device Management**.
- **Android:** Download `ca.crt`, then install it in **Settings > Security > Encryption & credentials > Install a certificate**.

---

## Related

- [Server Configuration](../config/server.md) — `force_https_redirect`, smart TCP edge, and internal CA settings
- [CLI Commands](./index.md)
- [Remotes](./remotes.md) — saved remote Gordon instances for `--remote`
