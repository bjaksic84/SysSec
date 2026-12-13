#!/usr/bin/env bash
# napad/e6/skeniraj.sh HOST_LAN_IP      (on the attacker machine in the LAN)
#
# E6, part 1: what a network attacker in the home LAN sees. Needs nmap.
set -Eeuo pipefail
host=${1:?usage: skeniraj.sh HOST_LAN_IP}
echo "E6 scan of $host at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
nmap -Pn -sV --version-light -p 22,80,443,5432,6379,8080,8081 "$host"
echo "--- all 65535 TCP ports (open ones only):"
nmap -Pn -p- --min-rate 2000 --open "$host" | sed -n '/PORT/,$p'
