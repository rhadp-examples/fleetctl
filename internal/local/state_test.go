package local

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/pki"
)

func TestUpTightensAStateDirectoryThatExists(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Setenv("ADMIN_EMAIL", "")
	// The first start stops at the missing email, after the directory exists.
	if _, err := Up(t.Context(), Options{StateDir: stateDir, FleetdPath: fleetdBin}); err == nil {
		t.Fatal("Up without ADMIN_EMAIL succeeded")
	}
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Errorf("state directory mode = %o, want 700", mode)
	}
}

func TestServerCertIsReissuedWhenTheMachineHasANewAddress(t *testing.T) {
	stateDir := t.TempDir()
	o := Options{StateDir: stateDir, Log: io.Discard}
	now := time.Now()
	ca, err := pki.NewCA(now)
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	if err := ca.Write(o.path(CACertFile), o.path(CAKeyFile)); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	old, err := pki.NewServerCert(ca, now, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	if err := old.Write(o.path(ServerCertFile), o.path(ServerKeyFile)); err != nil {
		t.Fatalf("write server certificate: %v", err)
	}

	added := net.ParseIP("192.0.2.10")
	machineAddresses = func() ([]string, []net.IP) {
		return []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1"), added}
	}
	t.Cleanup(func() { machineAddresses = pki.MachineAddresses })

	if _, err := o.ensureCerts(now); err != nil {
		t.Fatalf("ensureCerts: %v", err)
	}
	cur, err := pki.Load(o.path(ServerCertFile), o.path(ServerKeyFile))
	if err != nil {
		t.Fatalf("load server certificate: %v", err)
	}
	if !slices.ContainsFunc(cur.Cert.IPAddresses, added.Equal) {
		t.Errorf("server certificate IPs = %v, want %v among them", cur.Cert.IPAddresses, added)
	}
	if err := cur.Cert.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("reissued certificate is not signed by the same CA: %v", err)
	}
}

func TestDownLeavesAProcessThatReusedARecordedIDAlone(t *testing.T) {
	stateDir := t.TempDir()
	// An unrelated process that leads its own session, as the ones Up starts do.
	other := exec.Command("sleep", "30")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := other.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = other.Process.Kill()
		_ = other.Wait()
	})
	pidFile := filepath.Join(stateDir, FleetdPIDFile)
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(other.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatalf("write pid file: %v", err)
	}

	if err := Down(Options{StateDir: stateDir}); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("Down stopped an unrelated process whose id was recorded: %v", err)
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Errorf("the stale process id file is still there: %v", err)
	}
}
