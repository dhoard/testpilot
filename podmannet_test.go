package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A job's own Podman, in a container of images/linux/podman.Dockerfile, gives
// its containers slirp4netns's network, 10.0.2.0/24 unless told. On a host of
// that network a Forgejo job's container could not reach the runner's cache
// by this machine's address, as was seen on December 17, 2026. So the start
// scripts tell Podman the first of four networks that holds none of the
// machine's routes and resolvers, which the image's testpilot-podman-net
// prints. An image without that helper has slirp4netns's own, as before. GitLab's cache is given to the job's
// containers at that network's second address, which is this machine's own
// 127.0.0.1 once slirp4netns may pass it, so no address of the host is in it.
func TestPodmanNetworkOfAJob(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	// Only the tools the scripts need and the stand-ins are found, so that a
	// Docker or Podman of this computer is not taken for the image's.
	tools := t.TempDir()
	for _, name := range []string{"bash", "sh", "cat", "cut", "ls", "pwd", "python3", "sed", "seq", "sleep", "od", "tr", "rm", "head", "awk", "grep"} {
		if path, err := exec.LookPath(name); err == nil {
			os.Symlink(path, filepath.Join(tools, name))
		} else if name == "python3" {
			t.Skip("the stand-in for Podman needs python3")
		}
	}
	onLinux(tools)
	// images/linux/podman.Dockerfile puts the helper in the image by this name.
	os.Symlink(filepath.Join(here, "podman-net"), filepath.Join(tools, "testpilot-podman-net"))
	mktemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Skip("there is no mktemp")
	}
	os.WriteFile(filepath.Join(tools, "mktemp"), []byte("#!/bin/sh\nexec "+mktemp+" -d \"$TMPDIR/tmp.XXXXXXXX\"\n"), 0o755)
	const head = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"
	route := func(dest, mask string) string {
		return "eth0\t" + dest + "\t00000000\t0001\t0\t0\t100\t" + mask + "\t0\t0\t0\n"
	}
	const gateway = "eth0\t00000000\t0101A8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n"
	for _, c := range []struct {
		name, script, key string
		routes, resolvers string
		options           string
		cache             string
		bare              bool // the image has no testpilot-podman-net
	}{
		{name: "an ordinary host", script: "start-gitlab", key: "7 tok https://g.example.com cache=unix:/run/cache.sock",
			routes: gateway + route("0001A8C0", "00FFFFFF"), resolvers: "nameserver 192.168.1.1\n",
			options: `"cidr=10.0.2.0/24", "allow_host_loopback=true"`, cache: `ServerAddress = "10.0.2.2:47111"`},
		{name: "a host of slirp4netns's own network", script: "start-gitlab", key: "7 tok https://g.example.com cache=unix:/run/cache.sock",
			routes: gateway + route("0002000A", "00FFFFFF"), resolvers: "nameserver 10.0.2.3\n",
			options: `"cidr=10.153.84.0/24", "allow_host_loopback=true"`, cache: `ServerAddress = "10.153.84.2:47111"`},
		{name: "no cache, so the host's 127.0.0.1 stays closed", script: "start-gitlab", key: "7 tok https://g.example.com",
			routes: gateway + route("0002000A", "00FFFFFF"), options: `"cidr=10.153.84.0/24"`},
		{name: "one address of the network alone", script: "start-forgejo", key: "5 uuid tok https://f.example.com linux cache=unix:/run/cache.sock",
			routes: gateway + route("0F02000A", "FFFFFFFF"), options: `"cidr=10.153.84.0/24"`},
		{name: "a resolver in the network", script: "start-forgejo", key: "5 uuid tok https://f.example.com linux",
			routes: gateway + route("0001A8C0", "00FFFFFF"), resolvers: "search lan\nnameserver 10.0.2.3\n", options: `"cidr=10.153.84.0/24"`},
		{name: "a host of all of 10", script: "start-forgejo", key: "5 uuid tok https://f.example.com linux",
			routes: gateway + route("0000000A", "000000FF"), options: `"cidr=172.30.84.0/24"`},
		{name: "an ordinary host", script: "start-forgejo", key: "5 uuid tok https://f.example.com linux",
			routes: gateway + route("0001A8C0", "00FFFFFF"), resolvers: "nameserver 192.168.1.1\n", options: `"cidr=10.0.2.0/24"`},
		{name: "every one of the four taken", script: "start-forgejo", key: "5 uuid tok https://f.example.com linux",
			routes: route("0000000A", "000000FF") + route("00001EAC", "0000FFFF") + route("0000A8C0", "0000FFFF"), options: `"cidr=10.0.2.0/24"`},
		{name: "routes that cannot be read", script: "start-forgejo", key: "5 uuid tok https://f.example.com linux", routes: "-", options: `"cidr=10.0.2.0/24"`},
		{name: "an image without the helper", script: "start-gitlab", key: "7 tok https://g.example.com cache=unix:/run/cache.sock", bare: true,
			routes: gateway + route("0002000A", "00FFFFFF"), options: `"cidr=10.0.2.0/24", "allow_host_loopback=true"`, cache: `ServerAddress = "10.0.2.2:47111"`},
	} {
		bin := t.TempDir()
		// Podman's service notes the settings it was started with, and makes its socket.
		os.WriteFile(filepath.Join(bin, "podman"), []byte("#!/bin/sh\ncat \"$CONTAINERS_CONF_OVERRIDE\" > \"$BIN/conf\"\npython3 -c 'import os, socket, sys; os.chdir(os.path.dirname(sys.argv[1][7:])); socket.socket(socket.AF_UNIX).bind(\"podman.sock\")' \"$4\"\n"), 0o755)
		os.WriteFile(filepath.Join(bin, "gitlab-runner"), []byte("#!/bin/sh\ncat config.toml > \"$BIN/config\"\n"), 0o755)
		os.WriteFile(filepath.Join(bin, "forgejo-runner"), []byte("#!/bin/sh\necho \"$DOCKER_HOST\" > \"$BIN/config\"\n"), 0o755)
		os.WriteFile(filepath.Join(bin, "socat"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		routes := filepath.Join(bin, "routes")
		if c.routes != "-" {
			os.WriteFile(routes, []byte(head+c.routes), 0o600)
		}
		os.WriteFile(filepath.Join(bin, "resolvers"), []byte(c.resolvers), 0o600)
		path := tools
		if c.bare {
			// The same tools, without the helper.
			path = t.TempDir()
			found, _ := os.ReadDir(tools)
			for _, f := range found {
				if f.Name() != "testpilot-podman-net" {
					real, _ := filepath.EvalSymlinks(filepath.Join(tools, f.Name()))
					if f.Type()&os.ModeSymlink == 0 {
						real = filepath.Join(tools, f.Name())
					}
					os.Symlink(real, filepath.Join(path, f.Name()))
				}
			}
		}
		cmd := exec.Command("bash", filepath.Join(here, c.script), "docker")
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + path, "HOME=" + bin, "TMPDIR=" + bin, "BIN=" + bin, "TESTPILOT_KEY=" + c.key,
			"TESTPILOT_ROUTES=" + routes, "TESTPILOT_RESOLVERS=" + filepath.Join(bin, "resolvers")}
		out, err := cmd.CombinedOutput()
		conf, _ := os.ReadFile(filepath.Join(bin, "conf"))
		config, _ := os.ReadFile(filepath.Join(bin, "config"))
		if want := "[engine]\nnetwork_cmd_options = [" + c.options + "]\n"; string(conf) != want {
			t.Errorf("%s, %s: Podman was told %q, want %q. It gave %v and said %s", c.script, c.name, conf, want, err, out)
		}
		if strings.Contains(string(config), "ServerAddress") != (c.cache != "") || !strings.Contains(string(config), c.cache) {
			t.Errorf("%s, %s: the runner read\n%s", c.script, c.name, config)
		}
	}
}
