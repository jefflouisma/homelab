# House services

The house stack runs on Ubuntu/k3s on **g913, `192.168.1.10`**. Its manifests are in [apps/house](apps/house/); Argo CD's `house` application deploys that directory recursively.

| Service | Entry point |
| --- | --- |
| Fenrir / Moonlight | `192.168.1.221`; pairing at <http://192.168.1.221:47989/> |
| Jellyfin | `http://jellyfin.barleta.local` |
| Home Assistant | `http://homeassistant.barleta.local` |
| Agent Zero | `http://agent-zero.barleta.local` |
| Mattermost | `http://mattermost.barleta.local` |
| Prowlarr | `http://prowlarr.barleta.local` |

See the [Fenrir guide](apps/house/fenrir/README.md) for streaming/controller behavior and [operations](../docs/operations.md) for deployment, health, and rollback.

GPU containers use the Ubuntu-installed NVIDIA driver and Container Toolkit. Keep their working privileges, GPU library/device mounts, input devices, and supplementary group 996 when changing manifests. `nvidia-device-init.yaml` remains active. Validate real game video and controller input after GPU-related changes.

Home Assistant keeps user configuration on its PVC and uses a `Recreate` strategy. Git declares only its core location settings and its reverse-proxy trust. The time zone is in the Deployment, and the home latitude, longitude and elevation are in the sealed `homeassistant-location.yaml` (sealed because this repository is public). An init container writes those four values into the `homeassistant:` block of `configuration.yaml` at every pod start, so change them in Git, not in the file. It preserves the rest of the file, including automations and integrations.

The Traefik route needs `use_x_forwarded_for` enabled and the trusted proxy `10.42.0.0/16`, the k3s pod network (cluster-cidr). Traefik and cloudflared reach Home Assistant from pod IPs. LAN clients connect directly and are not trusted as proxies, so Home Assistant rejects a LAN request that carries `X-Forwarded-For` with HTTP 400. Home Assistant 2026.12 keeps these settings in `.storage/http` on the PVC (**Settings > System > Network**) and ignores an `http:` block in `configuration.yaml`, so the init container removes that block. The same init container enforces both settings from `HA_HTTP_TRUSTED_PROXIES` in the Deployment at every pod start. It changes only those two keys, in the stable config and in any pending config Home Assistant would try first. It keeps the previous file as `.storage/http.before-declared-config`. A change made in the UI lasts only until the next pod start, so change the trusted proxies in Git. Update the declared network if the k3s cluster-cidr ever changes. Without these settings, requests through `homeassistant.barleta.local` return HTTP 400.

The pod uses host networking so device discovery and callbacks (mDNS/SSDP, Sonos, HomeKit, ONVIF push) work; Home Assistant therefore also listens directly on `http://192.168.1.10:8123`.

Former Harvester instructions are historical and available in Git commit `5a22b7a`. The active host configuration is in `bootstrap/`.

## Matter

The [Matter Server deployment](apps/house/matter-server.yaml) runs the [official self-managed container](https://github.com/matter-js/matterjs-server/blob/v1.6.1/docs/docker.md) on the same node as Home Assistant. Home Assistant OS support does not cover this deployment. Host networking lets the controller use LAN IPv6 and mDNS through the single default interface. Verify multicast and IPv6 routes learned from existing Thread border routers after host network changes.

Use the manual Matter integration in Home Assistant with IPv4 loopback, port `5580` and path `/ws`. The controller API has no authentication. Keep it on loopback with no Service, ingress or external forwarding. Local host processes and other host-network pods share that trust boundary. The dashboard is disabled and controller output is suppressed to keep device and commissioning data out of logs. Check the pod probes, local `/health` response and loaded integration for readiness. Use the [Companion app sharing flow](https://www.home-assistant.io/integrations/matter/#sharing-a-device-from-another-platform-with-home-assistant) for devices already paired elsewhere.

Keep the `matter-server-data` claim and its private fabric directory across rollouts. The deployment uses one replica, `Recreate` and a directory lock. For rollback, disable the integration in Home Assistant if necessary and set replicas to zero in Git. Preserve the claim manifest and its Argo retention annotations. Deleting the claim destroys local-path data. Before upgrades, take an encrypted offline backup of the stopped controller's full volume. Restore a compatible image and the same fabric before re-enabling the integration. Never run two copies of a fabric.
