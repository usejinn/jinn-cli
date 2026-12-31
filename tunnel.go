package main

import (
	"context"
	"crypto/ecdh"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	jinn "usejinn.com/go"
)

type tunnelPortSpec struct {
	BindHost   string `json:"bind_host"`
	LocalPort  int    `json:"local_port"` // 0 asks the OS for an ephemeral local port
	RemotePort uint16 `json:"remote_port"`
}

func parseTunnelPortSpec(raw, defaultHost string) (tunnelPortSpec, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return tunnelPortSpec{}, errors.New("empty port specification")
	}
	if defaultHost == "" {
		defaultHost = "127.0.0.1"
	}
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		p, err := parsePortNum(parts[0], false)
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid port %q: %w", raw, err)
		}
		return tunnelPortSpec{BindHost: defaultHost, LocalPort: p, RemotePort: uint16(p)}, nil
	case 2:
		lp, err := parsePortNum(parts[0], true)
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid local port in %q: %w", raw, err)
		}
		rp, err := parsePortNum(parts[1], false)
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid remote port in %q: %w", raw, err)
		}
		return tunnelPortSpec{BindHost: defaultHost, LocalPort: lp, RemotePort: uint16(rp)}, nil
	case 3:
		host := strings.TrimSpace(parts[0])
		if host == "" {
			host = defaultHost
		}
		lp, err := parsePortNum(parts[1], true)
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid local port in %q: %w", raw, err)
		}
		rp, err := parsePortNum(parts[2], false)
		if err != nil {
			return tunnelPortSpec{}, fmt.Errorf("invalid remote port in %q: %w", raw, err)
		}
		return tunnelPortSpec{BindHost: host, LocalPort: lp, RemotePort: uint16(rp)}, nil
	default:
		return tunnelPortSpec{}, fmt.Errorf("invalid port spec %q (expected PORT or LOCAL:REMOTE)", raw)
	}
}

func parsePortNum(s string, allowZero bool) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, errors.New("must be an integer")
	}
	minPort := 1
	if allowZero {
		minPort = 0
	}
	if n < minPort || n > 65535 {
		return 0, fmt.Errorf("must be %d..65535", minPort)
	}
	return n, nil
}

// tunnelCmd forwards one or more loopback TCP ports from a running machine or
// active run to localhost through an E2E encrypted pipe.
//
//	jinn tunnel [--bind 127.0.0.1] [--user USER] run_…|MACHINE PORT [LOCAL:REMOTE…]
func tunnelCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("tunnel", flag.ContinueOnError)
	bindHost := fs.String("bind", "127.0.0.1", "local address to bind (default 127.0.0.1)")
	user := fs.String("user", "", "Linux user inside the VM (default jinn)")
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
			if !strings.Contains(a, "=") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		positional = append(positional, a)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return usageError(err.Error())
	}
	if len(positional) < 2 {
		return usageError("usage: jinn tunnel [--bind HOST] [--user USER] run_…|MACHINE PORT [LOCAL:REMOTE…]")
	}
	target := positional[0]
	specs := make([]tunnelPortSpec, 0, len(positional)-1)
	for _, raw := range positional[1:] {
		sp, err := parseTunnelPortSpec(raw, *bindHost)
		if err != nil {
			return usageError(err.Error())
		}
		specs = append(specs, sp)
	}

	c, err := client()
	if err != nil {
		return err
	}
	priv, pub, err := jinn.NewE2EKeyPair()
	if err != nil {
		return err
	}
	req := jinn.TunnelRequest{User: *user, ClientPublicKey: pub}
	var ticket jinn.TunnelTicket
	if jinnRun(target) {
		ticket, err = c.OpenTunnelWith(ctx, target, req)
	} else {
		ticket, err = c.OpenMachineTunnelWith(ctx, target, req)
	}
	if err != nil {
		return err
	}
	return runTunnel(ctx, target, ticket, priv, specs, os.Stdout, os.Stderr)
}

func runTunnel(ctx context.Context, target string, ticket jinn.TunnelTicket, priv *ecdh.PrivateKey, specs []tunnelPortSpec, out, errOut io.Writer) error {
	// Bind local listeners first so port conflicts fail before opening a VM lease.
	type boundForward struct {
		spec tunnelPortSpec
		ln   net.Listener
	}
	bound := make([]boundForward, 0, len(specs))
	closeBound := func() {
		for _, b := range bound {
			_ = b.ln.Close()
		}
	}
	for _, sp := range specs {
		addr := net.JoinHostPort(sp.BindHost, strconv.Itoa(sp.LocalPort))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			closeBound()
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
			sp.LocalPort = tcpAddr.Port
		}
		bound = append(bound, boundForward{spec: sp, ln: ln})
	}
	defer closeBound()

	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	pipe, err := jinn.DialE2E(dialCtx, ticket.RelayURL, "tunnel", ticket.Run, ticket.Ticket, ticket.HostPublicKey, priv)
	cancelDial()
	if err != nil {
		return fmt.Errorf("connect tunnel: %w", err)
	}
	defer pipe.Close()

	tctx, cancel := context.WithCancel(ctx)
	defer cancel()

	mux := jinn.NewTunnelMux(tctx, jinn.TunnelMuxConfig{
		Recv: pipe.Recv,
		Send: pipe.Send,
		OnOpenErr: func(remotePort uint16, err error) {
			if errOut != nil && !asJSON {
				fmt.Fprintf(errOut, "tunnel :%d: %v\n", remotePort, err)
			}
		},
	})

	if asJSON {
		forwards := make([]tunnelPortSpec, len(bound))
		for i, b := range bound {
			forwards[i] = b.spec
		}
		emit(map[string]any{"target": target, "forwards": forwards})
	} else {
		fmt.Fprintf(out, "Tunneling %s (E2E encrypted):\n", target)
		for _, b := range bound {
			fmt.Fprintf(out, "  %s:%d -> vm:%d\n", b.spec.BindHost, b.spec.LocalPort, b.spec.RemotePort)
		}
		fmt.Fprintln(out, "Press Ctrl+C to stop.")
	}

	var acceptWG sync.WaitGroup
	for _, b := range bound {
		acceptWG.Add(1)
		go func(bf boundForward) {
			defer acceptWG.Done()
			for {
				conn, err := bf.ln.Accept()
				if err != nil {
					return
				}
				go mux.Open(conn, bf.spec.RemotePort)
			}
		}(b)
	}

	go func() {
		<-tctx.Done()
		closeBound()
		_ = pipe.Close()
	}()

	err = mux.Run()
	cancel()
	closeBound()
	acceptWG.Wait()
	mux.Close()
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return errors.New("tunnel disconnected")
	}
	return nil
}
