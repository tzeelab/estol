#!/usr/bin/env bash
# The dedicated colima VM for estol: start, stop, status, delete. Optional: estol works with any docker daemon on this
# machine, this script only makes one that holds nothing but leases.
# The profile is $ESTOL_VM, or the old $AGENTBED_VM, default "agentbed". The default keeps the old product name on purpose:
# it is a stored name (the docker socket is ~/.colima/agentbed/docker.sock, and existing installs point their config at it).
# colima rewrites the docker CLI config and switches the current docker context to the profile it starts; a throw-away
# DOCKER_CONFIG keeps that away from ~/.docker, and --activate=false asks colima not to make the profile the active
# context, so the contexts you use every day stay as they are.
# Size: 4 CPU, 6 GiB, 20 GiB disk by default. In one measurement (ten concurrent leases of the tests of a private Go service,
# 3 repetitions) the VM used 3.1 GiB at the peak (3102 to 3143 MiB). Override with CPUS, MEM (GiB), DISK (GiB) on first start.
# Needs colima. --vm-type vz is the macOS Virtualization framework; this script is tested only on macOS with Apple Silicon.
set -eu
P=${ESTOL_VM:-${AGENTBED_VM:-agentbed}}
dc=$(mktemp -d); trap 'rm -rf "$dc"' EXIT
case ${1:-status} in
  start)  DOCKER_CONFIG=$dc colima start -p "$P" --cpu "${CPUS:-4}" --memory "${MEM:-6}" --disk "${DISK:-20}" --vm-type vz --runtime docker --activate=false ;;
  stop)   DOCKER_CONFIG=$dc colima stop -p "$P" ;;
  status) colima list | awk -v p="$P" 'NR==1 || $1==p' ;;
  delete) echo "deleting colima profile $P (all its containers and images)"; DOCKER_CONFIG=$dc colima delete -p "$P" -f -d ;;
  *) echo "usage: vm.sh start|stop|status|delete" >&2; exit 2 ;;
esac
