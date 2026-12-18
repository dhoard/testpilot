#!/usr/bin/env bash
# Adds Docker to an Ubuntu image, for jobs that run containers of their own.
# It is a script for images/build-qemu.sh, and runs in the guest. A job is
# root on its machine already, so its user may use Docker.
set -euo pipefail
. "$(dirname "$0")/fetch.sh"

export DEBIAN_FRONTEND=noninteractive
sudo apt-get update -q
sudo -E apt-get install -yq docker.io docker-buildx docker-compose-v2
sudo usermod -aG docker "$(id -un)"
sudo rm -rf /var/lib/apt/lists/*
