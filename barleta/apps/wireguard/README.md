# WireGuard VPN

A WireGuard server on g913 that gives remote clients access to the home LAN (`192.168.1.0/24`), including Home Assistant at `http://192.168.1.10:8123`. Argo CD's `wireguard` application deploys this directory into the `wireguard` namespace.

| | |
| --- | --- |
| Public entry | UDP `51820` on `192.168.1.10` (CNI `hostPort`); the gateway forwards the public UDP port here |
| Tunnel subnet | `172.27.66.0/24`; server `.1`, `phone` `.2` |
| Client endpoint | The home's public IPv4 address, written only into client configurations (never into this repository). No dynamic DNS name exists yet, so clients need a new configuration if the address changes |
| Client MTU | `1370` (pod `eth0` is 1450 under flannel, minus 80 bytes of WireGuard overhead) |
| Keys | `wireguard-keys` SealedSecret: `server.key` and one `<peer>.psk` per peer |
| Peers | `WG_PEERS` in [wireguard.yaml](wireguard.yaml): name, public key, tunnel address |

## How it works

The tunnel is the host kernel's WireGuard module. The `setup` init container creates `wg0` in the pod's own network namespace, loads the keys and peers, and installs an nftables table that forwards tunnel traffic out of the pod's `eth0` with masquerade. Clients reach the LAN through the normal k3s pod egress path, so the host's routes, firewall and hostNetwork services (Home Assistant, Matter, Traefik, flannel) are unchanged. Clients cannot reach each other, the k3s pod network (`10.42.0.0/16`) or the service network (`10.43.0.0/16`), and nothing on the LAN can open a connection into the tunnel.

Only `setup` runs as root, and NET_ADMIN is its only capability. The long-running container is non-root with no capabilities and no key material; it holds the pod open. Both have read-only root filesystems. A NetworkPolicy admits only UDP 51820 to the pod. The Deployment uses `Recreate` because the host port can belong to one pod at a time. Nothing persists on the host, so a pod, k3s or host restart simply runs `setup` again.

## Automatic image updates

The image (`image/Dockerfile`) is Alpine with `wireguard-tools-wg`, `iproute2-minimal` and `nftables`. [wireguard-image.yml](../../../.github/workflows/wireguard-image.yml) runs daily at 11:17 UTC, on pushes that touch this directory, and on demand. It rebuilds from the newest Alpine 3.x with every package upgrade and runs the Deployment's real `setup` script in the candidate image on the runner's kernel. It then compares the installed packages with those of the deployed image. When they differ, it pushes `ghcr.io/jefflouisma/wireguard:<alpine>-<UTC timestamp>` and commits the new `tag@digest` to `wireguard.yaml` on `main`. Argo CD syncs that commit and recreates the pod, which interrupts the tunnel for a few seconds. Clients reconnect on their own.

To deploy a fresh build at once, run the workflow manually with `force` checked (`gh workflow run wireguard-image.yml -f force=true`).

GitHub disables scheduled workflows after 60 days without repository activity. If that happens, re-enable the workflow in the Actions tab.

The WireGuard protocol itself is the Ubuntu kernel module, so its fixes arrive with Ubuntu kernel updates (unattended-upgrades) and take effect after a reboot.

## Add a peer

Generate keys on a workstation, not on g913, and keep the plaintext under `/Volumes/4TB_Drive/tmp/`:

```sh
export TMPDIR=/Volumes/4TB_Drive/tmp/
umask 077; mkdir -p "$TMPDIR/wg-peer" && cd "$TMPDIR/wg-peer"
wg genkey | tee laptop.key | wg pubkey > laptop.pub
wg genpsk > laptop.psk
kubeseal --fetch-cert --controller-namespace kube-system --controller-name sealed-secrets-controller > cert.pem
kubectl create secret generic wireguard-keys -n wireguard --dry-run=client -o yaml \
  --from-file=laptop.psk=laptop.psk \
  | kubeseal --cert cert.pem --scope namespace-wide --format yaml \
      --merge-into "$OLDPWD/barleta/apps/wireguard/wireguard-keys.yaml"
```

Run the last command from the repository root (or adjust the path). `--merge-into` adds the new key and keeps the existing encrypted values. It also drops the file's header comment; restore it before committing. Then:

1. Add a line to `WG_PEERS` in `wireguard.yaml` with the name, `laptop.pub` and the next free address, for example `laptop <public key> 172.27.66.3/32`. Changing `WG_PEERS` rolls the pod, which loads the new peer.
2. Write the client configuration from the template below and import it on the device (`qrencode -t ansiutf8 < laptop.conf` for a phone).
3. `make validate`, commit to `main`, and wait for the `wireguard` application to be Synced and Healthy.
4. Delete `$TMPDIR/wg-peer` once the client has its configuration.

To remove a peer, delete its `WG_PEERS` line and its `<name>.psk` entry under `encryptedData`, then commit.

```ini
[Interface]
PrivateKey = <laptop.key>
Address = 172.27.66.3/32
MTU = 1370

[Peer]
PublicKey = s8Uy0wj/HQhLI39/zhJP53jC7oPG4Zw8gWe7d845RmI=
PresharedKey = <laptop.psk>
AllowedIPs = 192.168.1.0/24, 172.27.66.0/24
Endpoint = <public hostname or address>:51820
PersistentKeepalive = 25
```

`s8Uy0wj/HQhLI39/zhJP53jC7oPG4Zw8gWe7d845RmI=` is the server's public key. The configuration above is a split tunnel: only home LAN and tunnel traffic use the VPN. For a full tunnel, set `AllowedIPs = 0.0.0.0/0` and add `DNS = 192.168.1.254` (the gateway) under `[Interface]`. The server already forwards and masquerades general internet traffic.

## Check it

```sh
kubectl get applications.argoproj.io wireguard -n argocd
kubectl logs -n wireguard deploy/wireguard -c setup
```

The `setup` log lists the peers and the `wg show` output, which hides private and preshared keys. For live handshakes and transfer counters, read the interface from the pod's namespaces on g913. This is read-only and uses the `wg` binary inside the container, because the host has no wireguard-tools:

```sh
CID=$(sudo k3s crictl ps -q --name '^wireguard$' --label io.kubernetes.pod.namespace=wireguard)
PID=$(sudo k3s crictl inspect --output go-template --template '{{.info.pid}}' "$CID")
sudo nsenter -t "$PID" -n -m wg show wg0
```
