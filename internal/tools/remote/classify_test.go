package remote

import "testing"

func TestReadOnlyAccepts(t *testing.T) {
	for _, c := range []string{
		"uptime",
		"df -h",
		"ps aux | grep nginx",
		"pgrep -a nginx",
		"systemctl status nginx",
		"journalctl -u nginx -n 50 --no-pager",
		"pct list",
		"pct exec 104 -- pgrep -a nginx",
		"pct exec 104 -- df -h",
		"qm list",
		"docker ps --format '{{.Names}}'",
		"kubectl get pods -A",
		"ip -br addr",
		"ip route show",
		"free -m && uptime",
		"cat /etc/os-release",
		"tail -n 20 /var/log/syslog 2>/dev/null",
		"ping -c 3 10.0.0.1",
		"find /var/log -name '*.gz' -size +10M",
		"awk '{print $1}' /proc/loadavg",
		"top -b -n 1 | head -20",
		"ls -la /etc/nginx; cat /etc/hostname",
		"timeout 5 dig example.com",
	} {
		if !ReadOnly(c) {
			t.Errorf("needs approval but is a query: %q", c)
		}
	}
}

func TestReadOnlyRefuses(t *testing.T) {
	for _, c := range []string{
		"", "reboot", "rm -rf /tmp/x", "systemctl restart nginx", "pct reboot 104", "pct stop 104", "qm shutdown 103",
		"pct exec 104 -- rm -rf /", "pct exec 104 -- bash", "pct exec 104 pgrep x",
		"echo hi > /etc/motd", "cat a >> b", "ls & reboot", "ls `reboot`", "ls $(reboot)", "echo ${HOME}",
		"echo \"$(reboot)\"", "ls; reboot", "ps | sh", "uptime\nreboot", "sudo cat /etc/hostname",
		"cat /etc/shadow", "cat /root/.ssh/id_ed25519", "cat /etc/pve/priv/authkey.key",
		"find / -name x -delete", "find / -exec rm {} ;", "sed -i s/a/b/ f", "sed s/a/b/ f",
		"awk 'BEGIN{system(\"reboot\")}'", "ip addr add 10.0.0.1/24 dev eth0", "ip link set eth0 down",
		"date -s 2020-01-01", "docker rm x", "docker run alpine", "kubectl delete pod x", "kubectl apply -f x",
		"journalctl --vacuum-time=1d", "ping 8.8.8.8", "top", "apt install x", "zfs destroy pool/x",
		"curl http://x", "python3 -c 'print(1)'", "bash -c 'ls'", "'unterminated", "qm guest exec 103 -- ls",
		"pvesh create /nodes", "dpkg -i x.deb", "ls |", "| ls",
	} {
		if ReadOnly(c) {
			t.Errorf("ran without approval: %q", c)
		}
	}
}
