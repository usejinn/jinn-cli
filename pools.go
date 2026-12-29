package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	jinn "usejinn.com/go"
)

// ── Pools ────────────────────────────────────────────────────────────

func poolsCmd(ctx context.Context) error {
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Pools(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		emit(list)
		return nil
	}
	for _, p := range list {
		fb := p.Fallback
		if fb == "" {
			fb = "strict"
		}
		fmt.Printf("%-20s %-6s %-14s %-8s hosts=%d/%d free=%d/%dMiB\n",
			p.Name, p.Arch, p.Storage, fb, p.OnlineHosts, p.TotalHosts, p.FreeMemoryMiB, p.MemoryMiB)
	}
	return nil
}

func poolCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError("usage: jinn pool create|show|update|rm …")
	}
	switch args[0] {
	case "create":
		return poolCreate(ctx, args[1:])
	case "show":
		return poolShow(ctx, args[1:])
	case "update":
		return poolUpdate(ctx, args[1:])
	case "rm":
		if len(args) != 2 {
			return usageError("usage: jinn pool rm NAME")
		}
		c, err := client()
		if err != nil {
			return err
		}
		if err := c.DeletePool(ctx, args[1]); err != nil {
			return err
		}
		if asJSON {
			emit(map[string]string{"deleted": args[1]})
		}
		return nil
	default:
		return usageError("usage: jinn pool create|show|update|rm …")
	}
}

func poolCreate(ctx context.Context, args []string) error {
	var name string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name = args[0]
		args = args[1:]
	}
	fs := flag.NewFlagSet("pool create", flag.ContinueOnError)
	storage := fs.String("storage", "managed", "pool storage mode: managed or zero-knowledge")
	fallback := fs.String("fallback", "", "spillover when hosts are offline/full: managed (only for managed storage)")
	arch := fs.String("arch", "amd64", "host architecture (amd64)")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error())
	}
	if name == "" && fs.NArg() == 1 {
		name = fs.Arg(0)
	} else if name == "" || fs.NArg() > 0 {
		return usageError("usage: jinn pool create NAME [--storage managed|zero-knowledge] [--fallback managed] [--arch amd64]")
	}
	st := strings.ReplaceAll(strings.TrimSpace(*storage), "-", "_")
	c, err := client()
	if err != nil {
		return err
	}
	p, err := c.CreatePool(ctx, jinn.PoolRequest{
		Name:     name,
		Arch:     *arch,
		Storage:  st,
		Fallback: *fallback,
	})
	if err != nil {
		return err
	}
	if asJSON {
		emit(p)
		return nil
	}
	fmt.Printf("%s pool %s (arch=%s storage=%s fallback=%s)\n", paint(green, "✓"), paint(cyan, p.Name), p.Arch, p.Storage, fallbackLabel(p.Fallback))
	return nil
}

func poolShow(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usageError("usage: jinn pool show NAME")
	}
	c, err := client()
	if err != nil {
		return err
	}
	p, err := c.Pool(ctx, args[0])
	if err != nil {
		return err
	}
	if asJSON {
		emit(p)
		return nil
	}
	fmt.Printf("name:     %s\n", p.Name)
	fmt.Printf("arch:     %s\n", p.Arch)
	fmt.Printf("storage:  %s\n", p.Storage)
	fmt.Printf("fallback: %s\n", fallbackLabel(p.Fallback))
	fmt.Printf("hosts:    %d/%d online (%d/%d MiB free, %d vCPUs)\n", p.OnlineHosts, p.TotalHosts, p.FreeMemoryMiB, p.MemoryMiB, p.VCPUs)
	for _, h := range p.Hosts {
		fmt.Printf("  %-28s %-18s %-8s %d/%d MiB\n", h.ID, hostLabel(h), hostStatus(h), h.FreeMemoryMiB, h.MemoryMiB)
	}
	return nil
}

func poolUpdate(ctx context.Context, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usageError("usage: jinn pool update NAME --fallback managed|\"\"")
	}
	fs := flag.NewFlagSet("pool update", flag.ContinueOnError)
	fallback := fs.String("fallback", "", "spillover policy: managed or empty for strict")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(err.Error())
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if !set["fallback"] || fs.NArg() > 0 {
		return usageError("usage: jinn pool update NAME --fallback managed|\"\"")
	}
	c, err := client()
	if err != nil {
		return err
	}
	p, err := c.UpdatePool(ctx, args[0], jinn.PoolUpdateRequest{Fallback: fallback})
	if err != nil {
		return err
	}
	if asJSON {
		emit(p)
		return nil
	}
	fmt.Printf("%s pool %s fallback=%s\n", paint(green, "✓"), paint(cyan, p.Name), fallbackLabel(p.Fallback))
	return nil
}

func fallbackLabel(fb string) string {
	if fb == "" {
		return "strict"
	}
	return fb
}

// ── Hosts ────────────────────────────────────────────────────────────

func hostsCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("hosts", flag.ContinueOnError)
	pool := fs.String("pool", "", "filter by pool name")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error())
	}
	c, err := client()
	if err != nil {
		return err
	}
	list, err := c.Hosts(ctx, *pool)
	if err != nil {
		return err
	}
	if asJSON {
		emit(list)
		return nil
	}
	for _, h := range list {
		fmt.Printf("%-28s %-16s %-18s %-8s %d/%d MiB  %dvCPU\n",
			h.ID, h.Pool, hostLabel(h), hostStatus(h), h.FreeMemoryMiB, h.MemoryMiB, h.VCPUs)
	}
	return nil
}

func hostCmd(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError("usage: jinn host create|join|drain|undrain|rm …")
	}
	switch args[0] {
	case "create":
		return hostCreate(ctx, args[1:])
	case "join":
		return hostJoin(ctx, args[1:])
	case "drain":
		return hostDrain(ctx, args[1:], true)
	case "undrain":
		return hostDrain(ctx, args[1:], false)
	case "rm":
		if len(args) != 2 {
			return usageError("usage: jinn host rm rnr_…")
		}
		c, err := client()
		if err != nil {
			return err
		}
		if err := c.DeleteHost(ctx, args[1]); err != nil {
			return err
		}
		if asJSON {
			emit(map[string]string{"deleted": args[1]})
		}
		return nil
	default:
		return usageError("usage: jinn host create|join|drain|undrain|rm …")
	}
}

func hostCreate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("host create", flag.ContinueOnError)
	pool := fs.String("pool", "", "pool name (required)")
	name := fs.String("name", "", "host display name")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error())
	}
	if *pool == "" || fs.NArg() > 0 {
		return usageError("usage: jinn host create --pool NAME [--name HOSTNAME]")
	}
	c, err := client()
	if err != nil {
		return err
	}
	res, err := c.CreateHost(ctx, jinn.HostRequest{Pool: *pool, Name: *name})
	if err != nil {
		return err
	}
	if asJSON {
		emit(res)
		return nil
	}
	fmt.Printf("%s registered host %s in pool %s\n", paint(green, "✓"), paint(cyan, res.Host.ID), res.Host.Pool)
	fmt.Printf("\nRun on your Linux x86_64 machine (with /dev/kvm):\n")
	fmt.Printf("  curl -fsSL https://usejinn.com/install-host.sh | sudo \\\n")
	fmt.Printf("    RUNNER_ID=%s RUNNER_TOKEN=%s \\\n", res.Host.ID, res.Token)
	fmt.Printf("    RUNNER_URL=%s RELAY_URL=%s sh\n", res.RunnerURL, res.RelayURL)
	fmt.Fprintf(os.Stderr, "\nSave the token now — Jinn stores only its SHA-256 hash.\n")
	return nil
}

func hostDrain(ctx context.Context, args []string, draining bool) error {
	if len(args) != 1 {
		verb := "drain"
		if !draining {
			verb = "undrain"
		}
		return usageError("usage: jinn host " + verb + " rnr_…")
	}
	c, err := client()
	if err != nil {
		return err
	}
	var h jinn.Host
	if draining {
		h, err = c.DrainHost(ctx, args[0])
	} else {
		h, err = c.UndrainHost(ctx, args[0])
	}
	if err != nil {
		return err
	}
	if asJSON {
		emit(h)
		return nil
	}
	fmt.Printf("%s %s (%s)\n", paint(cyan, h.ID), hostLabel(h), hostStatus(h))
	return nil
}

// hostJoin enrolls the current Linux x86_64 machine directly into a pool:
// registers the host via API, downloads and SHA-256-verifies jinn-host,
// writes /etc/jinn/host.json (0600), and enables jinn-host.service.
func hostJoin(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("host join", flag.ContinueOnError)
	pool := fs.String("pool", "", "pool name (required)")
	name := fs.String("name", defaultSSHKeyName(), "host display name")
	dataDir := fs.String("data-dir", "/var/lib/jinn", "host data directory")
	memMiB := fs.Int("memory-mib", 0, "VM memory cap in MiB (0 = auto)")
	vcpus := fs.Int("vcpus", 0, "host vCPU cap (0 = nproc)")
	storeDir := fs.String("store-dir", "", "zero-knowledge local directory (SSD, NAS, or FUSE mount)")
	s3Bucket := fs.String("s3-bucket", "", "zero-knowledge host-local S3 bucket")
	s3Endpoint := fs.String("s3-endpoint", "", "custom S3-compatible endpoint URL")
	s3Region := fs.String("s3-region", "us-east-1", "S3 region")
	s3Prefix := fs.String("s3-prefix", "", "optional key prefix in S3 bucket")
	s3PathStyle := fs.Bool("s3-path-style", false, "use path-style S3 URLs (MinIO / custom S3)")
	s3AccessKey := fs.String("s3-access-key", "", "S3 access key ID (or S3_ACCESS_KEY env)")
	s3SecretKey := fs.String("s3-secret-key", "", "S3 secret access key (or S3_SECRET_KEY env)")
	if err := fs.Parse(args); err != nil {
		return usageError(err.Error())
	}
	if *pool == "" || fs.NArg() > 0 {
		return usageError("usage: sudo jinn host join --pool NAME [--name HOSTNAME] [--memory-mib N] [--vcpus N] [--store-dir PATH | --s3-bucket B …]")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return errors.New("jinn host join requires Linux x86_64")
	}
	if os.Geteuid() != 0 {
		return errors.New("jinn host join must run as root (use sudo -E jinn host join …)")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return errors.New("/dev/kvm not found: KVM virtualization is required")
	}
	for _, bin := range []string{"ip", "nft", "systemctl"} {
		if _, err := exec.LookPath(bin); err != nil {
			return fmt.Errorf("missing required host tool %q", bin)
		}
	}

	c, err := client()
	if err != nil {
		return err
	}
	res, err := c.CreateHost(ctx, jinn.HostRequest{Pool: *pool, Name: *name})
	if err != nil {
		return err
	}

	if err := bootstrapHostBinary(ctx, res.RunnerURL, res.Host.ID, res.Token, "/usr/local/sbin/jinn-host"); err != nil {
		return err
	}
	for _, dir := range []string{"/etc/modules-load.d", "/etc/sysctl.d", "/etc/tmpfiles.d", "/etc/jinn", "/var/log/jinn", *dataDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	_ = exec.CommandContext(ctx, "modprobe", "kvm").Run()
	_ = exec.CommandContext(ctx, "modprobe", "vhost_vsock").Run()
	_ = os.WriteFile("/etc/modules-load.d/jinn.conf", []byte("kvm\nvhost_vsock\n"), 0o644)
	_ = os.WriteFile("/etc/sysctl.d/98-jinn-forwarding.conf", []byte("net.ipv4.ip_forward = 1\nvm.max_map_count = 262144\n"), 0o644)
	_ = exec.CommandContext(ctx, "sysctl", "-w", "net.ipv4.ip_forward=1", "vm.max_map_count=262144").Run()
	_ = os.WriteFile("/sys/kernel/mm/ksm/run", []byte("0\n"), 0o644)
	_ = os.WriteFile("/etc/tmpfiles.d/jinn-ksm.conf", []byte("w /sys/kernel/mm/ksm/run - - - - 0\n"), 0o644)
	configureHostFirewallForwarding(ctx)

	storage := map[string]any{}
	if *s3Bucket != "" {
		ak := *s3AccessKey
		if ak == "" {
			ak = os.Getenv("S3_ACCESS_KEY")
		}
		sk := *s3SecretKey
		if sk == "" {
			sk = os.Getenv("S3_SECRET_KEY")
		}
		if ak == "" || sk == "" {
			return errors.New("--s3-bucket requires --s3-access-key/--s3-secret-key (or S3_ACCESS_KEY/S3_SECRET_KEY)")
		}
		storage["s3"] = map[string]any{
			"endpoint":          *s3Endpoint,
			"bucket":            *s3Bucket,
			"region":            *s3Region,
			"prefix":            *s3Prefix,
			"path_style":        *s3PathStyle,
			"access_key_id":     ak,
			"secret_access_key": sk,
		}
	} else if *storeDir != "" {
		storage["dir"] = *storeDir
	}

	cfgDoc := map[string]any{
		"runner_id":    res.Host.ID,
		"runner_token": res.Token,
		"runner_url":   res.RunnerURL,
		"relay_url":    res.RelayURL,
		"data_dir":     *dataDir,
		"memory_mib":   *memMiB,
		"vcpus":        *vcpus,
		"storage":      storage,
	}
	cfgBytes, _ := json.MarshalIndent(cfgDoc, "", "  ")
	if err := os.WriteFile("/etc/jinn/host.json", append(cfgBytes, '\n'), 0o600); err != nil {
		return err
	}
	const unit = `[Unit]
Description=Jinn BYO VM host
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/sbin/jinn-host --config /etc/jinn/host.json
StandardOutput=append:/var/log/jinn/host.log
StandardError=append:/var/log/jinn/host.log
Restart=always
RestartSec=1
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`
	if err := os.WriteFile("/etc/systemd/system/jinn-host.service", []byte(unit), 0o644); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "enable", "--now", "jinn-host").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now jinn-host: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if asJSON {
		emit(res.Host)
		return nil
	}
	fmt.Printf("%s joined host %s to pool %s (systemd: jinn-host.service)\n", paint(green, "✓"), paint(cyan, res.Host.ID), res.Host.Pool)
	return nil
}

func bootstrapHostBinary(ctx context.Context, runnerURL, runnerID, token, dst string) error {
	boot := make([]byte, 6)
	_, _ = rand.Read(boot)
	zero := strings.Repeat("0", 64)
	body, _ := json.Marshal(map[string]any{
		"op":       "poll",
		"host":     runnerID + ":join" + hex.EncodeToString(boot),
		"wait":     0,
		"draining": true,
		"software": map[string]string{"arch": "amd64", "host": zero, "kernel": zero, "e2fsck": zero},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, runnerURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	hc := &http.Client{Timeout: 5 * time.Minute}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("bootstrap poll: %w", err)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bootstrap poll HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var polled struct {
		TargetSoftware *struct {
			Host string `json:"host"`
		} `json:"target_software"`
		SoftwareEndpoint string `json:"software_endpoint"`
		SoftwareCookie   string `json:"software_cookie"`
	}
	if err := json.Unmarshal(raw, &polled); err != nil || polled.TargetSoftware == nil || polled.TargetSoftware.Host == "" || polled.SoftwareEndpoint == "" {
		return fmt.Errorf("bootstrap poll returned incomplete software manifest")
	}
	wantSHA := polled.TargetSoftware.Host
	if b, err := os.ReadFile(dst); err == nil {
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) == wantSHA {
			return nil
		}
	}
	dlURL := "https://" + strings.TrimPrefix(strings.TrimSuffix(polled.SoftwareEndpoint, "/"), "https://") + "/software/" + wantSHA
	dreq, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return err
	}
	dreq.Header.Set("Cookie", polled.SoftwareCookie)
	dres, err := hc.Do(dreq)
	if err != nil {
		return fmt.Errorf("download jinn-host: %w", err)
	}
	defer dres.Body.Close()
	if dres.StatusCode != http.StatusOK {
		return fmt.Errorf("download jinn-host: HTTP %d", dres.StatusCode)
	}
	tmp := dst + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, cerr := io.Copy(f, io.TeeReader(dres.Body, h))
	clerr := f.Close()
	if cerr != nil || clerr != nil {
		_ = os.Remove(tmp)
		if cerr != nil {
			return cerr
		}
		return clerr
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		_ = os.Remove(tmp)
		return fmt.Errorf("jinn-host sha256 mismatch: got %s want %s", got, wantSHA)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func hostLabel(h jinn.Host) string {
	if h.Name != "" {
		return h.Name
	}
	return "-"
}

func hostStatus(h jinn.Host) string {
	switch {
	case h.RevokedAt != nil:
		return "revoked"
	case h.AdminDraining || h.Draining:
		return "draining"
	case h.Online:
		return "online"
	default:
		return "offline"
	}
}

// configureHostFirewallForwarding adds one scoped outbound-initiated forward
// rule for Jinn VM interfaces (fnvh+) when UFW or firewalld is active, logging
// loudly so the operator always sees the exact firewall change.
func configureHostFirewallForwarding(ctx context.Context) {
	if _, err := exec.LookPath("ufw"); err == nil {
		if out, err := exec.CommandContext(ctx, "ufw", "status").Output(); err == nil && strings.Contains(string(out), "Status: active") {
			fmt.Fprintln(os.Stderr, "==> [FIREWALL] UFW is active; adding scoped VM egress rule:")
			fmt.Fprintln(os.Stderr, "    ufw route allow in on fnvh+ comment 'jinn-vm-egress'")
			fmt.Fprintln(os.Stderr, "    (Jinn's per-VM nftables rules still drop all host, LAN/RFC1918, IPv6, and port 25 traffic.)")
			if res, err := exec.CommandContext(ctx, "ufw", "route", "allow", "in", "on", "fnvh+", "comment", "jinn-vm-egress").CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "    warning: ufw rule failed: %v: %s\n", err, strings.TrimSpace(string(res)))
			}
			return
		}
	}
	if _, err := exec.LookPath("firewall-cmd"); err == nil {
		if err := exec.CommandContext(ctx, "firewall-cmd", "--state").Run(); err == nil {
			fmt.Fprintln(os.Stderr, "==> [FIREWALL] firewalld is active; adding scoped zone 'jinn-vm' (target=DROP) + policy 'jinn-vm-egress' for fnvh+:")
			fmt.Fprintln(os.Stderr, "    (Jinn's per-VM nftables rules still drop all host, LAN/RFC1918, IPv6, and port 25 traffic.)")
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--new-zone=jinn-vm").Run()
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--zone=jinn-vm", "--set-target=DROP").Run()
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--zone=jinn-vm", "--add-interface=fnvh+").Run()
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--new-policy=jinn-vm-egress").Run()
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--policy=jinn-vm-egress", "--add-ingress-zone=jinn-vm").Run()
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--policy=jinn-vm-egress", "--add-egress-zone=ANY").Run()
			_ = exec.CommandContext(ctx, "firewall-cmd", "--permanent", "--policy=jinn-vm-egress", "--set-target=ACCEPT").Run()
			if res, err := exec.CommandContext(ctx, "firewall-cmd", "--reload").CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "    warning: firewall-cmd reload failed: %v: %s\n", err, strings.TrimSpace(string(res)))
			}
			return
		}
	}
	if _, err := exec.LookPath("iptables"); err == nil {
		if out, err := exec.CommandContext(ctx, "iptables", "-S", "FORWARD").Output(); err == nil && strings.Contains(string(out), "-P FORWARD DROP") {
			fmt.Fprintln(os.Stderr, "==> [WARNING] iptables FORWARD policy is DROP (e.g. Docker) without UFW/firewalld.")
			fmt.Fprintln(os.Stderr, "    VMs will not have outbound internet until routed traffic for fnvh+ is allowed, e.g.:")
			fmt.Fprintln(os.Stderr, "    iptables -I DOCKER-USER 1 -i fnvh+ -j ACCEPT && iptables -I DOCKER-USER 2 -o fnvh+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT")
		}
	}
}
