package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const provisionScript = "app/mods/linear/provision.sh"

type provisionRun struct {
	stdout, stderr string
	err            error
	curlArgs       string
	home           string
}

func releaseArchive(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	zipper := gzip.NewWriter(&buffer)
	archive := tar.NewWriter(zipper)
	body := []byte("#!/bin/sh\necho stand-in\n")
	if err := archive.WriteHeader(&tar.Header{Name: "herdr-linear", Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func platformKey() string {
	return runtime.GOOS + "_" + runtime.GOARCH
}

// runProvision runs the mod's provisioning script with a stand-in curl that
// serves archive for any URL and records the arguments it was given.
func runProvision(t *testing.T, archive []byte, pins string) provisionRun {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	stub := filepath.Join(dir, "stub")
	served := filepath.Join(dir, "served.tar.gz")
	argsLog := filepath.Join(dir, "curl-args")
	for _, d := range []string{home, stub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(served, archive, 0o644); err != nil {
		t.Fatal(err)
	}
	curl := "#!/bin/sh\necho \"$@\" >> '" + argsLog + "'\nout=\"\"\nwhile [ $# -gt 0 ]; do [ \"$1\" = -o ] && out=$2; shift; done\ncp '" + served + "' \"$out\"\n"
	if err := os.WriteFile(filepath.Join(stub, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("sh", provisionScript, "9.9.9", pins)
	command.Env = append(os.Environ(), "HOME="+home, "PATH="+stub+":"+os.Getenv("PATH"))
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	logged, _ := os.ReadFile(argsLog)
	return provisionRun{stdout: stdout.String(), stderr: stderr.String(), err: err, curlArgs: string(logged), home: home}
}

func TestProvisionInstallsAReleaseMatchingItsPinnedChecksum(t *testing.T) {
	archive := releaseArchive(t)
	run := runProvision(t, archive, platformKey()+"="+sha256Hex(archive))
	want := filepath.Join(run.home, ".local/share/herdr-linear/app/9.9.9/herdr-linear")
	if run.err != nil || run.stdout != want {
		t.Fatalf("err %v, stdout %q, stderr %q", run.err, run.stdout, run.stderr)
	}
}

func TestProvisionRefusesAReleaseNotMatchingItsPin(t *testing.T) {
	run := runProvision(t, releaseArchive(t), platformKey()+"="+strings.Repeat("0", 64))
	if run.err == nil || !strings.Contains(run.stderr, "checksum") {
		t.Fatalf("err %v, stderr %q", run.err, run.stderr)
	}
}

func TestProvisionRefusesAPlatformWithoutAPinBeforeDownloading(t *testing.T) {
	run := runProvision(t, releaseArchive(t), "plan9_386="+strings.Repeat("0", 64))
	if run.err == nil || run.curlArgs != "" {
		t.Fatalf("err %v, curl called with %q", run.err, run.curlArgs)
	}
}

func TestProvisionDownloadsOverHTTPSOnly(t *testing.T) {
	archive := releaseArchive(t)
	run := runProvision(t, archive, platformKey()+"="+sha256Hex(archive))
	if !strings.Contains(run.curlArgs, "--proto =https --proto-redir =https") {
		t.Fatalf("curl called with %q", run.curlArgs)
	}
}

func TestProvisionDownloadsFromTheFork(t *testing.T) {
	archive := releaseArchive(t)
	run := runProvision(t, archive, platformKey()+"="+sha256Hex(archive))
	if !strings.Contains(run.curlArgs, "https://github.com/MartinCamen/herdr-linear/releases/download/v9.9.9/") {
		t.Fatalf("curl called with %q", run.curlArgs)
	}
}

func TestPinChecksumsWritesTheReleaseSumsIntoTheMod(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "stub")
	if err := os.MkdirAll(filepath.Join(dir, "repo/app/mods/linear"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stub, 0o755); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(dir, "repo/app/mods/linear/main.js")
	if err := os.WriteFile(mod, []byte("before\nexport const LINEAR_SHA256 = {\n  \"old_one\": \"x\",\n};\nafter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sums := strings.Repeat("a", 64) + "  herdr-linear_1.2.3_darwin_arm64.tar.gz\n" + strings.Repeat("b", 64) + "  herdr-linear_1.2.3_linux_amd64.tar.gz\n"
	curl := "#!/bin/sh\nprintf '%s' '" + sums + "'\n"
	if err := os.WriteFile(filepath.Join(stub, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("sh", "scripts/pin-checksums.sh", "1.2.3", mod)
	command.Env = append(os.Environ(), "PATH="+stub+":"+os.Getenv("PATH"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	got, _ := os.ReadFile(mod)
	want := "before\nexport const LINEAR_SHA256 = {\n  \"darwin_arm64\": \"" + strings.Repeat("a", 64) + "\",\n  \"linux_amd64\": \"" + strings.Repeat("b", 64) + "\",\n};\nafter\n"
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
