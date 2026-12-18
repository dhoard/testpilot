package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A container pool takes the jobs of GitLab, Forgejo and Bitbucket with one
// image file, which runs the same setup script as a virtual machine's image
// and starts the same start script, as the user runner. Each has a pool file.
func TestServiceImage(t *testing.T) {
	b, _ := os.ReadFile("images/linux/service.Dockerfile")
	image := string(b)
	for _, line := range []string{
		"ARG SERVICE\n",
		"COPY guest/fetch.sh guest/setup-${SERVICE}.sh /tmp/setup/\n",
		"COPY guest/start-${SERVICE} /usr/local/bin/\n",
		"RUN ln -s \"start-$SERVICE\" /usr/local/bin/start-service\n",
		"USER runner\nWORKDIR /home/runner\nRUN bash \"/tmp/setup/setup-$SERVICE.sh\"",
		"\nENTRYPOINT [\"/usr/local/bin/start-service\"]\n",
	} {
		if !strings.Contains(image, line) {
			t.Errorf("service.Dockerfile has no %q", line)
		}
	}
	for _, service := range []string{"gitlab", "forgejo", "bitbucket"} {
		for _, script := range []string{"images/guest/setup-" + service + ".sh", "images/guest/start-" + service} {
			if _, err := os.Stat(script); err != nil {
				t.Errorf("the image of %s needs %s, %v", service, script, err)
			}
		}
		if !strings.Contains(image, service) {
			t.Errorf("service.Dockerfile does not name %s", service)
		}
		vars, err := readFiles([]string{"deploy/pools/" + service + ".env"})
		if err != nil || vars["IMAGE"] != "testpilot/runner-"+service || vars["BACKEND"] != "/opt/testpilot/backends/docker.sh" || vars["POOL"] != service || vars["GUEST_CMD"] != "" {
			t.Errorf("the pool file of %s has %v, %v", service, vars, err)
		}
	}
}

// In a container the start script is started by the name start-service, with
// no words, and its key is in TESTPILOT_KEY, as docker.sh gives it.
func TestServiceImageStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	here, _ := filepath.Abs("images/guest")
	for service, c := range map[string]struct{ key, runner, want string }{
		"gitlab":    {"7 tok https://gitlab.example.com", "gitlab-runner", "executor = \"shell\""},
		"forgejo":   {"7 u-u tok https://forgejo.example.com self-hosted", "forgejo-runner", "--label self-hosted:host"},
		"bitbucket": {"u-1 id-1 sec-1 w-w r-r", "java", "-Dbitbucket.pipelines.runner.runtime=linux-shell"},
	} {
		bin := t.TempDir()
		os.MkdirAll(filepath.Join(bin, "bitbucket-runner", "bin"), 0o700)
		os.WriteFile(filepath.Join(bin, c.runner), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\"; cat config.toml 2>/dev/null\n"), 0o755)
		onLinux(bin)
		if err := os.Symlink(filepath.Join(here, "start-"+service), filepath.Join(bin, "start-service")); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(filepath.Join(bin, "start-service"))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "HOME="+bin, "TMPDIR="+bin, "TESTPILOT_KEY="+c.key)
		if out, _ := cmd.CombinedOutput(); !strings.Contains(string(out), c.want) {
			t.Errorf("start-service of %s did not start its runner with %q\n%s", service, c.want, out)
		}
	}
}

// A pool of rootless Podman whose jobs run containers of their own has an
// image with a Podman in it, which gives the start script the word docker,
// and the four words that the help names, in its pool file.
func TestPodmanInsideImage(t *testing.T) {
	const words = `--cap-add SYS_ADMIN --device /dev/fuse --device /dev/net/tun --security-opt unmask=/proc/*`
	b, _ := os.ReadFile("images/linux/podman.Dockerfile")
	image := string(b)
	for _, line := range []string{"ARG IMAGE\nFROM ${IMAGE}\n", " podman fuse-overlayfs slirp4netns uidmap netavark aardvark-dns iptables ", "\nUSER runner\n", "\nCMD [\"docker\"]\n",
		"\nRUN echo 'unqualified-search-registries = [\"docker.io\"]' > /etc/containers/registries.conf.d/docker.conf\n"} {
		if !strings.Contains(image, line) {
			t.Errorf("podman.Dockerfile has no %q", line)
		}
	}
	// The runner's user is given every other user of the pool's container,
	// whatever its own number is. The container's users end at 65,535 when
	// it has users of its own, as podman.sh gives it, so the last range
	// ends there and not one further.
	if runtime.GOOS != "windows" {
		for u, want := range map[string]string{"1000": "runner:1:999\nrunner:1001:64535\n", "1001": "runner:1:1000\nrunner:1002:64534\n"} {
			out, err := exec.Command("bash", "-c", `u=$1; printf 'runner:1:%s\nrunner:%s:%s\n' "$((u - 1))" "$((u + 1))" "$((65535 - u))"`, "_", u).Output()
			if err != nil || string(out) != want || !strings.Contains(image, `printf 'runner:1:%s\nrunner:%s:%s\n' "$((u - 1))" "$((u + 1))" "$((65535 - u))"`) {
				t.Errorf("for the user %s the ranges are %q, %v", u, out, err)
			}
		}
	}
	help, _ := os.ReadFile("help/services.txt")
	if !strings.Contains(string(help), `DOCKER_ARGS="`+words+`"`) {
		t.Error("the help does not show the pool's four words")
	}
	for _, service := range []string{"gitlab", "forgejo"} {
		vars, err := readFiles([]string{"deploy/pools/" + service + "-podman.env"})
		if err != nil || vars["IMAGE"] != "testpilot/runner-"+service+"-podman" || vars["BACKEND"] != "/opt/testpilot/backends/podman.sh" || vars["DOCKER_ARGS"] != words || vars["POOL"] != service+"-podman" {
			t.Errorf("the Podman pool file of %s has %v, %v", service, vars, err)
		}
	}
}
