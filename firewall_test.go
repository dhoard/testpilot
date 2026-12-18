package main

import (
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The firewall drops what a job sends to these, which are addresses of a
// local network or of a cloud's metadata, and lets the others through.
func TestFirewallRanges(t *testing.T) {
	rules, err := os.ReadFile("deploy/testpilot.nft")
	if err != nil {
		t.Fatal(err)
	}
	var private []netip.Prefix
	for _, m := range regexp.MustCompile(`(?m)^define (?:private|multicast)[46] = \{(.*)\}`).FindAllStringSubmatch(string(rules), -1) {
		for _, p := range strings.Split(m[1], ",") {
			if p = strings.TrimSpace(p); !strings.Contains(p, "/") {
				p += map[bool]string{true: "/128", false: "/32"}[strings.Contains(p, ":")]
			}
			private = append(private, netip.MustParsePrefix(p))
		}
	}
	dropped := func(addr string) bool {
		for _, p := range private {
			if p.Contains(netip.MustParseAddr(addr)) {
				return true
			}
		}
		return false
	}
	for _, addr := range []string{"10.1.2.3", "172.16.0.1", "172.31.255.254", "192.168.1.1", "100.64.0.1", "100.100.100.200",
		"169.254.169.254", "fd00:ec2::254", "fd12:3456::1", "fe80::1", "fec0::2", "fec0:77::2", "feff::1",
		// where devices nearby answer whoever asks, by mDNS, LLMNR, SLP, SSDP and broadcast
		"224.0.0.251", "224.0.0.252", "224.0.1.22", "239.255.255.250", "255.255.255.255", "ff02::fb", "ff02::1", "ff02::1:3", "ff05::c",
		// and every other group, where a device may listen too, until a person names one
		"230.0.0.1", "239.192.0.1", "238.255.255.255", "ff0e::1", "ff12::1"} {
		if !dropped(addr) {
			t.Errorf("a job could reach %s", addr)
		}
	}
	for _, addr := range []string{"1.1.1.1", "172.32.0.1", "100.128.0.1", "140.82.112.3", "223.255.255.254", "2606:4700:4700::1111", "2001:db8::1"} {
		if dropped(addr) {
			t.Errorf("a job could not reach %s", addr)
		}
	}
	// A person names a group for QEMU guests by a line that the help shows,
	// which goes above the private addresses and so above these.
	job := nftChain(t, "job")
	if place(t, job, "ip daddr $multicast4 drop") < place(t, job, "ip daddr $private4 drop") || place(t, job, "ip6 daddr $multicast6 drop") < 0 {
		t.Error("a person's line for a group would not come before the rule that drops multicast")
	}
	help, _ := os.ReadFile("help/services.txt")
	if !strings.Contains(string(help), "\n    ip daddr 230.0.0.1 udp dport 1234 accept\n") {
		t.Error("the help does not show how a group is named for QEMU guests")
	}
}

// nftChain returns the rules of one chain of the table inet testpilot in
// deploy/testpilot.nft, without their comments.
func nftChain(t *testing.T, name string) []string {
	rules, err := os.ReadFile("deploy/testpilot.nft")
	if err != nil {
		t.Fatal(err)
	}
	_, inet, _ := strings.Cut(string(rules), "\ntable inet testpilot {\n")
	_, after, found := strings.Cut(inet, "\n  chain "+name+" {\n")
	if !found {
		t.Fatalf("the firewall has no chain %s", name)
	}
	body, _, _ := strings.Cut(after, "\n  }\n")
	var lines []string
	for line := range strings.Lines(body) {
		if line, _, _ = strings.Cut(line, "#"); strings.TrimSpace(line) != "" {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return lines
}

// place returns where a rule is in a chain, or fails.
func place(t *testing.T, chain []string, rule string) int {
	i := slices.Index(chain, rule)
	if i < 0 {
		t.Errorf("the firewall lacks %q among\n%s", rule, strings.Join(chain, "\n"))
	}
	return i
}

// Only what the user testpilot sends meets the rules for jobs. A packet that
// the kernel sends of its own has no user, and a rule that asks for any user
// but testpilot does not match it, so it fell to those rules, and a host
// with them loaded answered no neighbour that asked from a link-local
// address.
func TestFirewallJobsOnly(t *testing.T) {
	output, job := nftChain(t, "output"), nftChain(t, "job")
	place(t, output, `meta skuid "testpilot" goto job`)
	for _, rule := range output {
		if strings.Contains(rule, "drop") || strings.Contains(rule, "skuid !=") {
			t.Errorf("the output chain itself has %q, which the kernel's own packets would meet", rule)
		}
	}
	if place(t, job, "ct state established,related accept") != 0 {
		t.Error("a job's answers are not let through first")
	}
	for _, rule := range []string{"fib daddr type local drop", "ip daddr $private4 drop", "ip6 daddr $private6 drop"} {
		place(t, job, rule)
	}
}

// A neighbour on the host's own link with a public IPv6 address looks like
// the internet by its address. The rules learn the links from the addresses
// the host speaks from, and drop what a job sends there, after the lines by
// which a person allows a service of the local network.
func TestFirewallNeighbours(t *testing.T) {
	output := nftChain(t, "output")
	learns := place(t, output, "ip6 saddr 2000::/3 ct state new update @links6 { ip6 saddr & ffff:ffff:ffff:ffff:: }")
	if learns > place(t, output, `meta skuid "testpilot" goto job`) {
		t.Error("a job's own packet does not teach its link before it is judged")
	}
	for chain, rules := range map[string][2]string{
		"job":     {"ip daddr $private4 drop", "ip6 daddr & ffff:ffff:ffff:ffff:: @links6 drop"},
		"forward": {`iifname "tp0" ip daddr $private4 drop`, `iifname "tp0" ip6 daddr & ffff:ffff:ffff:ffff:: @links6 drop`},
	} {
		if c := nftChain(t, chain); place(t, c, rules[1]) < place(t, c, rules[0]) {
			t.Errorf("in the chain %s a person's line above the private addresses would not come before the neighbours", chain)
		}
	}
}

// Port 53 passes to loopback, to the resolvers that the host's other
// programs were seen to ask, and to the internet. Until one of them has
// asked, it passes anywhere, so that no host is left unable to resolve, and
// the pool's service asks once as it starts.
func TestFirewallResolvers(t *testing.T) {
	const asks = "meta l4proto { tcp, udp } th dport 53 jump "
	output, job := nftChain(t, "output"), nftChain(t, "job")
	if place(t, output, asks+"learn") < place(t, output, `meta skuid "testpilot" goto job`) {
		t.Error("a job's own question would teach the firewall a resolver")
	}
	if place(t, job, asks+"dns") > place(t, job, "fib daddr type local drop") {
		t.Error("a job's question to a resolver on this host is dropped before it is looked at")
	}
	for _, chain := range []string{"forward", "input"} {
		place(t, nftChain(t, chain), `iifname "tp0" `+asks+"dns")
	}
	for _, chain := range []string{"job", "forward", "input", "output"} {
		for _, rule := range nftChain(t, chain) {
			if strings.Contains(rule, "dport 53 accept") {
				t.Errorf("the chain %s lets port 53 through to any address, with %q", chain, rule)
			}
		}
	}
	if learn := nftChain(t, "learn"); !slices.Equal(learn[:3], []string{"ip daddr 127.0.0.0/8 return", "ip6 daddr ::1 return", "update @asked { th dport }"}) {
		t.Errorf("a question to a stub on loopback counts as one to a resolver, in\n%s", strings.Join(learn, "\n"))
	}
	if dns := nftChain(t, "dns"); dns[len(dns)-1] != "th dport != @asked accept" {
		t.Errorf("a host whose resolvers are not known yet cannot resolve, by\n%s", strings.Join(dns, "\n"))
	}
	unit, _ := os.ReadFile("deploy/testpilot@.service")
	loads, asksOnce := strings.Index(string(unit), "\nExecStartPre=+/usr/sbin/nft -f /opt/testpilot/testpilot.nft\n"), strings.Index(string(unit), "\nExecStartPre=-+/usr/bin/timeout 5 /bin/sh -c 'getent hosts ")
	if loads < 0 || asksOnce < loads {
		t.Error("the service does not ask a resolver once after it loads the firewall, with a limit of time and no harm if it fails")
	}
}

// A neighbour with a public IPv4 address, as every other server in a rented
// one's subnet has, looks like the internet by its address. The service
// tells the firewall the networks of the host's own addresses as the kernel
// has them, before it asks a resolver, and what a job sends there is
// dropped, after the lines by which a person allows a service.
func TestFirewallNeighbours4(t *testing.T) {
	rules, _ := os.ReadFile("deploy/testpilot.nft")
	if !strings.Contains(string(rules), "\n  set links4 { type ipv4_addr; flags interval; auto-merge; }\n") {
		t.Error("the firewall has no set for the host's own IPv4 networks")
	}
	for chain, rules := range map[string][2]string{
		"job":     {"ip daddr $private4 drop", "ip daddr @links4 drop"},
		"forward": {`iifname "tp0" ip daddr $private4 drop`, `iifname "tp0" ip daddr @links4 drop`},
	} {
		if c := nftChain(t, chain); place(t, c, rules[1]) < place(t, c, rules[0]) {
			t.Errorf("in the chain %s a person's line above the private addresses would not come before the neighbours", chain)
		}
	}
	place(t, nftChain(t, "learn"), "ip daddr @links4 update @resolvers4 { ip daddr }")
	unit, _ := os.ReadFile("deploy/testpilot@.service")
	loads := strings.Index(string(unit), "\nExecStartPre=+/usr/sbin/nft -f /opt/testpilot/testpilot.nft\n")
	fills := strings.Index(string(unit), "\nExecStartPre=-+/bin/sh -c 'ip -4 route show proto kernel scope link ")
	asks := strings.Index(string(unit), "\nExecStartPre=-+/usr/bin/timeout 5 /bin/sh -c 'getent hosts ")
	if loads < 0 || fills < loads || asks < fills || !strings.Contains(string(unit), " | grep -v default | ") || !strings.Contains(string(unit), "do nft add element inet testpilot links4 ") {
		t.Error("the service does not tell the firewall the host's networks, without a default route, after it loads it and before it asks a resolver")
	}
	// An older nft refuses a network that holds one already there, so the
	// largest is told first.
	if !strings.Contains(string(unit), " | sort -t/ -k2,2n | while read -r n; do nft add element ") {
		t.Error("the service does not tell the firewall the largest network first")
	}
}
