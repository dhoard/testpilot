package main

import (
	"net/netip"
	"os"
	"regexp"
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
	for _, m := range regexp.MustCompile(`(?m)^define private[46] = \{(.*)\}`).FindAllStringSubmatch(string(rules), -1) {
		for _, p := range strings.Split(m[1], ",") {
			private = append(private, netip.MustParsePrefix(strings.TrimSpace(p)))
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
		"169.254.169.254", "fd00:ec2::254", "fd12:3456::1", "fe80::1", "fec0::2", "fec0:77::2", "feff::1"} {
		if !dropped(addr) {
			t.Errorf("a job could reach %s", addr)
		}
	}
	for _, addr := range []string{"1.1.1.1", "172.32.0.1", "100.128.0.1", "140.82.112.3", "2606:4700:4700::1111", "2001:db8::1", "ff02::1"} {
		if dropped(addr) {
			t.Errorf("a job could not reach %s", addr)
		}
	}
}
