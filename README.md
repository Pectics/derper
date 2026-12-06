# Pectics/derper

A minimal, automatically updated container distribution of Tailscale's DERP server.

`ghcr.io/pectics/derper` builds the unmodified upstream `cmd/derper` for
`linux/amd64` and `linux/arm64`. The scratch image contains the static binary,
CA certificates, and license notices. It runs as UID and GID `65532` and takes
the [native DERP flags] directly.

[native DERP flags]: https://github.com/tailscale/tailscale/tree/main/cmd/derper

## Run with Docker Compose

Point `derp.example.com` at the server and allow inbound TCP 80 and 443 and UDP
3478. This example uses upstream Let's Encrypt certificate management and
Docker's default bridge network.

```yaml
services:
  derper:
    image: ghcr.io/pectics/derper:latest
    restart: unless-stopped
    ports:
      - "80:80/tcp"
      - "443:443/tcp"
      - "3478:3478/udp"
    volumes:
      - derper-state:/var/lib/derper
    command:
      - -a=:443
      - -hostname=derp.example.com
      - -certmode=letsencrypt
      - -certdir=/var/lib/derper/certs
      - -c=/var/lib/derper/derper.key

volumes:
  derper-state:
```

Run `docker compose up -d`. For the flags supported by a particular release,
run `docker run --rm ghcr.io/pectics/derper:latest -help`. Replace `latest` with
a published `vX.Y.Z` tag to select a specific release. TLS in ACME mode uses
container port 443. The runtime must permit the non-root process to bind low
ports, as Docker's default bridge networking does.

## Run without a domain

Replace `203.0.113.10` with the server's public IPv4 address. Manual mode
enables TLS on the custom TCP port and generates a self-signed certificate
with the IP as a subject alternative name. Allow TCP 8443 and UDP 53478
through the firewall.

```sh
docker run -d --name derper --restart unless-stopped \
  -p 8443:8443/tcp -p 53478:53478/udp \
  --mount type=volume,src=derper-state,dst=/var/lib/derper \
  ghcr.io/pectics/derper:latest \
  -a=:8443 -stun-port=53478 -http-port=-1 \
  -hostname=203.0.113.10 -certmode=manual \
  -certdir=/var/lib/derper/certs -c=/var/lib/derper/derper.key
```

Get the certificate fingerprint from `docker logs derper`. Merge this example
into your Tailnet policy, using the actual `sha256-raw:` value for `CertName`.
`DERPPort` and `STUNPort` are the ports that clients reach on the host.

```json
{
  "derpMap": {
    "Regions": {
      "900": {
        "RegionID": 900,
        "RegionCode": "custom",
        "RegionName": "Custom DERP",
        "Nodes": [
          {
            "Name": "900a",
            "RegionID": 900,
            "HostName": "203.0.113.10",
            "IPv4": "203.0.113.10",
            "IPv6": "none",
            "DERPPort": 8443,
            "STUNPort": 53478,
            "CertName": "sha256-raw:REPLACE_WITH_THE_64_HEX_DIGITS_FROM_THE_LOG"
          }
        ]
      }
    }
  }
}
```

For the Compose example, use `derp.example.com` for `HostName`, set the public IP
addresses if available, and omit `CertName`, `DERPPort`, and `STUNPort` to use
normal certificate validation and standard ports.

## Client verification

Run a host `tailscaled` from the same upstream revision and join it to the
Tailnet. Its policy must make the intended clients visible to that node. Mount
the socket's parent directory read-only and add the native flags. A directory
mount follows socket replacement when the host daemon restarts.

```text
--mount type=bind,src=/var/run/tailscale,dst=/run/tailscale,readonly
-verify-clients -socket=/run/tailscale/tailscaled.sock
```

Pass the mount to Docker before the image and the flags to `derper` after it.
The container UID needs directory search permission and write permission on
the Unix socket for `connect(2)`, accounting for any user-namespace mapping.
The read-only mount protects the filesystem. The host daemon authorizes LocalAPI
operations using the socket peer's credentials, so use an unprivileged,
non-operator UID for the `WhoIs` lookup.

## State and certificates

Keep the `-c` path and the writable `-certdir` on persistent storage. A
Docker-managed volume starts with the image's directory ownership. For a bind
mount, provision the host directory for UID and GID `65532` or their mapped
host IDs. Back up the DERP private key and certificates before replacing the
volume.

For externally managed TLS, bind-mount the certificate directory read-only
and use `-certmode=manual -certdir=/certs`. For `derp.example.com`, supply
`derp.example.com.crt` (PEM leaf followed by intermediates) and
`derp.example.com.key` (PEM private key). Grant the container UID access to the
files. Manual mode supports `-http-port=-1` to disable the extra HTTP listener.

Upstream Let's Encrypt mode handles renewal using the persisted cache. For
manual TLS, replace the files as a matching pair and restart the container.
For an automatically generated IP certificate, back up and remove the old
certificate and TLS key before starting `derper` to generate a fresh pair.
Coordinate the restart and `CertName` policy update so clients receive the new
fingerprint. Keep the independent DERP private key during TLS rotation.

## Verification

**CI** runs each image on a matching Linux runner. It checks CLI output, an
actual DERP packet relay over pinned TLS, bad-pin rejection, STUN replies on a
custom UDP port, disabled HTTP, externally issued TLS, Unix-socket admission
and rejection using a LocalAPI fixture, SIGTERM, restart, and persistence
after container recreation.

**Tailnet acceptance** uses a test Tailnet and a real host `tailscaled`.

1. Deploy the relay and add its `derpMap` entry. From two peers that are visible
   to the verifier, run `tailscale debug derp 900` and `tailscale netcheck`.
   Look for a successful TLS probe and a STUN response for the custom region.
   Port 80 and IPv6 diagnostics can fail in the IPv4-only example.
2. On the test peers, run `tailscale debug force-prefer-derp 900`. Use a network
   that prevents a direct path between the peers while leaving relay access
   available. Run `tailscale ping --tsmp --until-direct=false -c 5 <peer>` and
   look for `via DERP(custom)` replies. Clear the test preference with
   `tailscale debug force-prefer-derp 0`.
3. Set the same preference on a test client absent from the verifier's netmap.
   Check for a rejection of that client's node key in the relay logs.
4. Recreate the relay with the same volume. Confirm the fingerprint is
   unchanged and the allowed peers can relay again.

## Releases and licenses

[GitHub Actions] checks the latest stable upstream GitHub release twice daily.
The workflow can also be dispatched with a released `vX.Y.Z` tag. It publishes
the same OCI index tested on both architectures to GHCR. Version tags are
reused on subsequent runs. `latest` tracks the highest stable version that has
passed the container tests. Image labels record both repository revisions and
the upstream tag. Set the GHCR package visibility to **Public** after the first
publication to enable anonymous pulls.

To build locally, run `docker build --build-arg TAILSCALE_VERSION=vX.Y.Z -t derper:local .`
with a released upstream tag.

This repository is [MIT licensed](LICENSE). The upstream source is distributed
under the [BSD 3-Clause License], with a separate patent grant. The image
includes project and dependency notices in `/usr/share/licenses/derper`.

[GitHub Actions]: .github/workflows/release.yml
[BSD 3-Clause License]: https://github.com/tailscale/tailscale/blob/main/LICENSE
