# Minimal configurator for the kernel WireGuard module on g913.
#
# The image holds only the userspace tools that program the interface and its
# NAT rules: wg (wireguard-tools), ip (iproute2) and nft (nftables). Nothing in
# it listens on a socket; the tunnel itself runs in the host kernel.
#
# .github/workflows/wireguard-image.yml rebuilds this daily from the newest
# Alpine 3.x and commits the new tag@digest to the Deployment when the
# installed package set changes. See barleta/apps/wireguard/README.md.
ARG BASE_IMAGE=alpine:3
FROM ${BASE_IMAGE}

RUN apk upgrade --no-cache \
    && apk add --no-cache wireguard-tools-wg iproute2-minimal nftables

USER 65532:65532
