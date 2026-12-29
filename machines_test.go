package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureSSHConfigCreatesUpgradesAndIsIdempotent(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	cfgPath := filepath.Join(sshDir, "config")
	privPath := filepath.Join(sshDir, "id_ed25519")

	// 1. Creates ~/.ssh/config with 0600 permissions containing both *.ssh.usejinn.com and ssh.usejinn.com.
	added, err := ensureSSHConfig(cfgPath, home, "ssh.usejinn.com", privPath)
	if err != nil || !added {
		t.Fatalf("first call: added=%v err=%v", added, err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}
	b, _ := os.ReadFile(cfgPath)
	s := string(b)
	if !strings.Contains(s, "Host *.ssh.usejinn.com\n    User jinn\n    ProxyJump relay@ssh.usejinn.com\n    IdentityFile ~/.ssh/id_ed25519\n") {
		t.Fatalf("missing wildcard ProxyJump block:\n%s", s)
	}
	if !strings.Contains(s, "Host ssh.usejinn.com\n    IdentityFile ~/.ssh/id_ed25519\n    IdentitiesOnly yes\n") {
		t.Fatalf("missing jump host block:\n%s", s)
	}

	// 2. Idempotent when both Host blocks already exist.
	added, err = ensureSSHConfig(cfgPath, home, "ssh.usejinn.com", privPath)
	if err != nil || added {
		t.Fatalf("second call: added=%v err=%v", added, err)
	}

	// 3. Upgrades a legacy config that only had Host ssh.usejinn.com by appending Host *.ssh.usejinn.com.
	legacy := "Host ssh.usejinn.com\n    IdentityFile ~/.ssh/jinn_ed25519\n"
	if err := os.WriteFile(cfgPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	customKey := filepath.Join(sshDir, "jinn_ed25519")
	added, err = ensureSSHConfig(cfgPath, home, "ssh.usejinn.com", customKey)
	if err != nil || !added {
		t.Fatalf("upgrade call: added=%v err=%v", added, err)
	}
	b, _ = os.ReadFile(cfgPath)
	s = string(b)
	if strings.Count(s, "Host ssh.usejinn.com") != 1 || !strings.Contains(s, "Host *.ssh.usejinn.com\n    User jinn\n    ProxyJump relay@ssh.usejinn.com\n    IdentityFile ~/.ssh/jinn_ed25519\n") {
		t.Fatalf("unexpected upgraded config:\n%s", s)
	}
}
