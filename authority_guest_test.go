package main

import (
	"encoding/base64"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// On a machine, each service's start script writes the authority to a file
// and has its runner, git and what a job's actions run in check by it, with
// the machine's public ones beside it. Without the word nothing changes.
func TestGuestsTrustTheAuthority(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest scripts need bash")
	}
	srv, _ := ownServer(t)
	raw := srv.Certificate().Raw
	// Two certificates, as a chain has.
	word := "ca=" + base64.StdEncoding.EncodeToString(raw) + "," + base64.StdEncoding.EncodeToString(raw)
	here, _ := filepath.Abs("images/guest")
	bin := t.TempDir()
	tmp := guestTemp(bin)
	shows := `echo "ssl=${SSL_CERT_FILE:-none} git=${GIT_SSL_CAINFO:-none} node=${NODE_EXTRA_CA_CERTS:-none}"; cat "${NODE_EXTRA_CA_CERTS:-/dev/null}"; echo "public=$(grep -c BEGIN "${SSL_CERT_FILE:-/dev/null}")"`
	for name, does := range map[string]string{
		"gitlab-runner":  `cat config.toml; cat authority.pem 2>/dev/null`,
		"forgejo-runner": `echo "$@"; cat config.yml 2>/dev/null; ` + shows,
		"run.sh":         `echo "args=$*"; ` + shows,
		"docker":         "exit 1",
	} {
		os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+does+"\n"), 0o755)
	}
	start := func(script, key string) string {
		cmd := exec.Command("bash", filepath.Join(here, script))
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+bin, "RUNNER_DIR="+bin,
			"TESTPILOT_KEY="+key, "TESTPILOT_JOB_FILE="+filepath.Join(bin, "job"))
		out, _ := cmd.CombinedOutput()
		return string(out)
	}
	// What was written is the certificates, as any program reads them.
	same := func(out string) bool {
		n := 0
		for rest := []byte(out); ; n++ {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				return n == 2
			}
			if string(block.Bytes) != string(raw) {
				return false
			}
		}
	}
	out := start("start-gitlab", "7 tok https://g.example.com cache=http://127.0.0.1:47111 "+word)
	if !strings.Contains(out, "  shell = \"bash\"\n  tls-ca-file = \""+tmp) || !strings.Contains(out, "/authority.pem\"\n") || !same(out) || strings.Index(out, "tls-ca-file") > strings.Index(out, "[runners.cache]") {
		t.Errorf("GitLab's runner was given\n%s", out)
	}
	if out := start("start-gitlab", "7 tok https://g.example.com"); strings.Contains(out, "tls-ca-file") || strings.Contains(out, "BEGIN") {
		t.Errorf("without the word GitLab's runner was given\n%s", out)
	}
	out = start("start-forgejo", "7 u-u tok https://f.example.com self-hosted "+word)
	for _, want := range []string{"--config config.yml", "--label self-hosted:host\n", "runner:\n  envs:\n    SSL_CERT_FILE: " + tmp, "    GIT_SSL_CAINFO: " + tmp, "    NODE_EXTRA_CA_CERTS: " + tmp,
		"container:\n  options: \"--volume " + tmp, "/trusted.pem:ro --volume ", "/authority.pem:ro\"\n  valid_volumes:\n    - ", "ssl=" + tmp, "/trusted.pem git=" + tmp, "/trusted.pem node=" + tmp} {
		if !strings.Contains(out, want) {
			t.Errorf("Forgejo's runner was not given %q\n%s", want, out)
		}
	}
	if !same(out[strings.Index(out, "ssl="):]) || strings.Contains(out, "public=0\n") || strings.Contains(out, "public=1\n") {
		t.Errorf("Forgejo's runner read\n%s", out)
	}
	if out := start("start-forgejo", "7 u-u tok https://f.example.com self-hosted"); strings.Contains(out, "--config") || !strings.Contains(out, "ssl=none git=none node=none") {
		t.Errorf("without the word Forgejo's runner was given\n%s", out)
	}
	out = start("start-runner", "jit "+word)
	if !strings.Contains(out, "args=--jitconfig jit\n") || !strings.Contains(out, "/trusted.pem git="+tmp) || !same(out[strings.Index(out, "ssl="):]) || strings.Contains(out, "public=0\n") {
		t.Errorf("GitHub's runner was given\n%s", out)
	}
	if out := start("start-runner", "jit"); !strings.Contains(out, "args=--jitconfig jit\n") || !strings.Contains(out, "ssl=none git=none node=none") {
		t.Errorf("without the word GitHub's runner was given\n%s", out)
	}
}

// guestTemp is the folder in which the guest scripts' mktemp makes its own,
// given TMPDIR. A Mac's mktemp takes the user's own folder of
// _CS_DARWIN_USER_TEMP_DIR where there is one, and TMPDIR only without it,
// as its manual says.
func guestTemp(tmpdir string) string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("getconf", "DARWIN_USER_TEMP_DIR").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			return strings.TrimSuffix(strings.TrimSpace(string(out)), "/")
		}
	}
	return tmpdir
}
