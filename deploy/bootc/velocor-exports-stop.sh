#!/bin/bash
# End the connections of every export as the appliance shuts down (velocor-exports-stop.service,
# after velod has stopped: its reconciler would set them up again).
#
# The kernel's targets otherwise serve until the kernel restarts: host writes still reach the
# arrays after md marked them clean for the reboot (they come back "not clean" and resync) and
# while the disks are being shut down. Hosts see the connections end and reconnect when the
# appliance is back (CSI hosts wait as long as it takes), as after any outage. Nothing here is
# kept: velod sets the exports up again from its database at the next start.
set -uo pipefail

cfg=/sys/kernel/config
ports=()
n=0
# NVMe/TCP: a subsystem unlinked from a port loses its controllers there.
for link in "$cfg"/nvmet/ports/*/subsystems/*; do
  [[ -L "$link" ]] || continue
  port="$(<"${link%/subsystems/*}/addr_trsvcid")"
  if rm -f "$link"; then n=$((n + 1)); ports+=("$port"); else echo "can't unlink ${link}" >&2; fi
done
# iSCSI: a target portal group disabled ends its sessions.
for enable in "$cfg"/target/iscsi/*/tpgt_*/enable; do
  [[ -e "$enable" && "$(<"$enable")" == 1 ]] || continue
  for np in "${enable%/enable}"/np/*; do
    [[ -d "$np" ]] && ports+=("${np##*:}")
  done
  if echo 0 >"$enable"; then n=$((n + 1)); else echo "can't disable ${enable%/enable}" >&2; fi
done
((n > 0)) || exit 0

# nvmet tears its controllers down in the background: wait (a little) for the hosts' connections
# to be gone, so the last writes are finished before the shutdown goes on.
mapfile -t ports < <(printf '%s\n' "${ports[@]}" | sort -u)
filter="$(printf ' or sport = :%s' "${ports[@]}")"
for _ in {1..50}; do
  left="$(ss -Htn state established "( ${filter# or } )" 2>/dev/null | wc -l)"
  ((left == 0)) && break
  sleep 0.1
done
echo "Ended the connections of ${n} export(s) for the shutdown$( ((left > 0)) && echo " (${left} still closing)")"
