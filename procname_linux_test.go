//go:build linux

package zip

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const testProcNameEnv = "ZIP_TEST_PRINT_COMM"

func TestMain(m *testing.M) {
	if os.Getenv(testProcNameEnv) == "1" {
		raw, err := os.ReadFile("/proc/self/comm")
		if err != nil {
			os.Stderr.WriteString(err.Error())
			os.Exit(2)
		}
		os.Stdout.WriteString(strings.TrimSpace(string(raw)))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestProcNameFromVerifiedFD(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := openVerified(exe, t.TempDir(), "hanzo-testsvc", "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	cmd := b.exec(nil)
	cmd.Env = append(os.Environ(), testProcNameEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("verified fd child failed: %v", err)
	}
	if got := string(out); got != "hanzo-testsvc" {
		t.Fatalf("/proc/self/comm = %q, want %q", got, "hanzo-testsvc")
	}
}

func TestProcNameTruncatedTo15Bytes(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := openVerified(exe, t.TempDir(), "hanzo-very-long-service-name", "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	cmd := b.exec(nil)
	cmd.Env = append(os.Environ(), testProcNameEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("verified fd child failed: %v", err)
	}
	want := "hanzo-very-long"
	if got := string(out); got != want {
		t.Fatalf("/proc/self/comm = %q, want %q", got, want)
	}
	// Avoid unused import warnings if exec isn't otherwise referenced.
	_ = exec.ErrNotFound
}
