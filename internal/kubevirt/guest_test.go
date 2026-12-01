package kubevirt

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/johnahull/k8s-dra-harness/internal/runconfig"
	"github.com/johnahull/k8s-dra-harness/pkg/clients"
)

func TestRunGuestCommandRetriesUntilSSHIsReady(t *testing.T) {
	attemptsFile := filepath.Join(t.TempDir(), "attempts")
	virtctl := filepath.Join(t.TempDir(), "virtctl")
	script := fmt.Sprintf(`#!/bin/sh
attempts=0
if [ -f %q ]; then attempts=$(cat %q); fi
attempts=$((attempts + 1))
printf '%%s' "$attempts" > %q
if [ "$attempts" -eq 1 ]; then
  echo 'Internal error occurred: dialing VM: dial tcp 10.0.0.1:22: connect: no route to host'
  exit 1
fi
echo GPU_PCI_VISIBLE
`, attemptsFile, attemptsFile, attemptsFile)
	if err := os.WriteFile(virtctl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	config := &runconfig.KubeVirtGuest{
		Virtctl:        virtctl,
		Username:       "fedora",
		Command:        "lspci -D -nn",
		ExpectedOutput: "GPU_PCI_VISIBLE",
	}

	if err := runGuestCommand(context.Background(), &clients.Settings{}, "test", "vmi", config, []byte("test key")); err != nil {
		t.Fatal(err)
	}
	attempts, err := os.ReadFile(attemptsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(attempts); got != "2" {
		t.Fatalf("virtctl attempts = %s, want 2", got)
	}
}

func TestRunGuestCommandDoesNotRetryAuthenticationFailure(t *testing.T) {
	attemptsFile := filepath.Join(t.TempDir(), "attempts")
	virtctl := filepath.Join(t.TempDir(), "virtctl")
	script := fmt.Sprintf("#!/bin/sh\nprintf '1' > %q\necho 'Permission denied (publickey)'\nexit 1\n", attemptsFile)
	if err := os.WriteFile(virtctl, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	config := &runconfig.KubeVirtGuest{
		Virtctl:  virtctl,
		Username: "fedora",
		Command:  "lspci -D -nn",
	}

	err := runGuestCommand(context.Background(), &clients.Settings{}, "test", "vmi", config, []byte("test key"))
	if err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("runGuestCommand error = %v, want authentication failure", err)
	}
	attempts, err := os.ReadFile(attemptsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(attempts); got != "1" {
		t.Fatalf("virtctl attempts = %s, want 1", got)
	}
}
