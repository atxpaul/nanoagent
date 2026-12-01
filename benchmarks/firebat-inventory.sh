#!/bin/sh
# Read-only inventory for M0. Changes nothing, needs no root, prints no secrets.
# Process arguments are reduced to llama-server flags; API keys are masked.
sec() { printf '\n## %s\n' "$1"; }

sec os; uname -srm; . /etc/os-release 2>/dev/null && echo "$PRETTY_NAME"
sec virtualization; systemd-detect-virt 2>/dev/null || echo unknown
sec cpu; nproc; sed -n 's/^model name[^:]*: //p' /proc/cpuinfo | head -1
sec memory; grep -E '^(MemTotal|MemAvailable|SwapTotal)' /proc/meminfo
sec power; cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor 2>/dev/null || echo "governor not visible"
sec gpu; ls /dev/dri 2>/dev/null; (lspci 2>/dev/null | grep -iE 'vga|display') || echo "lspci not available"
sec load; cat /proc/loadavg

sec llama-server
pid=$(pgrep -o -f '[l]lama-server' || true)
if [ -n "$pid" ]; then
  echo "pid $pid, VmRSS $(sed -n 's/^VmRSS:[[:space:]]*//p' "/proc/$pid/status" 2>/dev/null)"
  tr '\0' '\n' <"/proc/$pid/cmdline" 2>/dev/null |
    awk 'mask{print "***";mask=0;next} /^--api-key$/{print;mask=1;next} /^--api-key=/{print "--api-key=***";next} {print}' |
    tr '\n' ' '; echo
  model=$(tr '\0' '\n' <"/proc/$pid/cmdline" 2>/dev/null | awk 'n{print;exit} /^(-m|--model)$/{n=1}')
  if [ -r "$model" ]; then ls -l "$model" | awk '{print $5" bytes"}'; sha256sum "$model" | cut -d' ' -f1
  else echo "model file not readable by this user"; fi
else echo "not running, or not visible to this user"; fi

sec backend
for p in health v1/models; do
  printf '%s: ' "$p"; curl -s -m 5 "http://127.0.0.1:8080/$p" | head -c 400; echo
done

sec picoclaw
command -v picoclaw && picoclaw version 2>/dev/null | head -3
pgrep -f '[p]icoclaw' >/dev/null && echo "process running" || echo "no visible process"
