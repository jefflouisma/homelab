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

Home Assistant keeps user configuration on its PVC and uses a `Recreate` strategy. Git declares only its core location settings: the time zone in the Deployment, and the home latitude, longitude and elevation in the sealed `homeassistant-location.yaml` (sealed because this repository is public). An init container writes those four values into the `homeassistant:` block of `configuration.yaml` at every pod start, so change them in Git, not in the file. It preserves the rest of the file, including automations and integrations.

The Traefik route needs `use_x_forwarded_for` enabled and the trusted proxies `10.0.0.0/8` and `192.168.0.0/16`. Home Assistant 2026.12 keeps these in `.storage/http` on the PVC (**Settings > System > Network**) and ignores an `http:` block in `configuration.yaml`, so the init container removes that block. Without these settings, requests through `homeassistant.barleta.local` return HTTP 400.

The pod uses host networking so device discovery and callbacks (mDNS/SSDP, Sonos, HomeKit, ONVIF push) work; Home Assistant therefore also listens directly on `http://192.168.1.10:8123`.

Former Harvester instructions are historical and available in Git commit `5a22b7a`. The active host configuration is in `bootstrap/`.
