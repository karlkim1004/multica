The broker service denies all IP traffic by default. Before starting the
QA broker, resolve `api.openai.com` outside the service on the trusted QA
host. Install a root-owned service drop-in with the same approved address
in both directives, using /32 for IPv4 or /128 for IPv6.

```ini
[Service]
Environment=QA_PROVIDER_IP=<approved-ip>
IPAddressAllow=<approved-ip>/<prefix-length>
```

The broker uses the numeric address and verifies TLS using
`api.openai.com`. It does not resolve DNS inside the service. If the provider
rotates the address, replace the drop-in and rerun the egress preflight.
Verify the host enforces the systemd IP policy before provisioning OAuth.
