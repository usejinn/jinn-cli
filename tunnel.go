package main

import (
	"bytes"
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
	"sync/atomic"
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

	mux := newClientTunnelMux(tctx, pipe, errOut)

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
				go mux.handleLocalConn(conn, bf.spec.RemotePort)
			}
		}(b)
	}

	go func() {
		<-tctx.Done()
		closeBound()
		_ = pipe.Close()
	}()

	err = mux.readLoop()
	cancel()
	closeBound()
	acceptWG.Wait()
	mux.closeAll()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

const maxClientRecvBuf = 2 * jinn.TunnelInitialWindow

type clientTunnelMux struct {
	ctx    context.Context
	pipe   *jinn.E2EPipe
	errOut io.Writer
	nextID atomic.Uint32

	mu      sync.Mutex
	streams map[uint32]*clientTunnelStream
	closed  bool
	wg      sync.WaitGroup
}

func newClientTunnelMux(ctx context.Context, pipe *jinn.E2EPipe, errOut io.Writer) *clientTunnelMux {
	return &clientTunnelMux{
		ctx:     ctx,
		pipe:    pipe,
		errOut:  errOut,
		streams: map[uint32]*clientTunnelStream{},
	}
}

func (m *clientTunnelMux) send(kind byte, payload []byte) error {
	return m.pipe.Send(kind, payload)
}

func (m *clientTunnelMux) handleLocalConn(conn net.Conn, remotePort uint16) {
	id := m.nextID.Add(1)
	sctx, scancel := context.WithCancel(m.ctx)
	s := &clientTunnelStream{
		id:         id,
		mux:        m,
		conn:       conn,
		ctx:        sctx,
		cancel:     scancel,
		openCh:     make(chan error, 1),
		sendWindow: jinn.TunnelInitialWindow,
		winNotify:  make(chan struct{}, 1),
		recvNotify: make(chan struct{}, 1),
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		scancel()
		_ = conn.Close()
		return
	}
	m.streams[id] = s
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()

	if err := m.send(jinn.TunnelOpen, jinn.EncodeTunnelOpenPayload(id, remotePort)); err != nil {
		m.removeStream(id, s)
		return
	}

	select {
	case err := <-s.openCh:
		if err != nil {
			if m.errOut != nil && !asJSON {
				fmt.Fprintf(m.errOut, "tunnel :%d: %v\n", remotePort, err)
			}
			m.removeStream(id, s)
			return
		}
	case <-sctx.Done():
		m.removeStream(id, s)
		return
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		s.pumpToLocal()
	}()
	go func() {
		defer ioWG.Done()
		s.pumpFromLocal()
	}()
	ioWG.Wait()
	m.removeStream(id, s)
}

func (m *clientTunnelMux) readLoop() error {
	for {
		kind, body, err := m.pipe.Recv()
		if err != nil {
			if m.ctx.Err() != nil {
				return nil
			}
			return errors.New("tunnel disconnected")
		}
		id, payload, err := jinn.DecodeTunnelPayload(body)
		if err != nil || id == 0 {
			continue
		}
		s := m.getStream(id)
		if s == nil {
			continue
		}
		switch kind {
		case jinn.TunnelOpenOK:
			s.signalOpen(nil)
		case jinn.TunnelOpenErr:
			msg := strings.TrimSpace(string(payload))
			if msg == "" {
				msg = "connection refused"
			}
			s.signalOpen(errors.New(msg))
		case jinn.TunnelData:
			if len(payload) == 0 {
				continue
			}
			if !s.pushRecv(payload) {
				m.abortStream(id, s, true)
			}
		case jinn.TunnelCloseWrite:
			s.markRemoteEOF()
		case jinn.TunnelClose:
			m.abortStream(id, s, false)
		case jinn.TunnelWindow:
			if delta, err := jinn.DecodeTunnelWindow(payload); err == nil {
				s.addSendWindow(delta)
			}
		}
	}
}

func (m *clientTunnelMux) getStream(id uint32) *clientTunnelStream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams[id]
}

func (m *clientTunnelMux) removeStream(id uint32, s *clientTunnelStream) {
	m.mu.Lock()
	if m.streams[id] == s {
		delete(m.streams, id)
	}
	m.mu.Unlock()
	s.closeLocal()
}

func (m *clientTunnelMux) abortStream(id uint32, s *clientTunnelStream, notifyPeer bool) {
	was := s.closeLocal()
	m.mu.Lock()
	if m.streams[id] == s {
		delete(m.streams, id)
	}
	m.mu.Unlock()
	if notifyPeer && !was {
		_ = m.send(jinn.TunnelClose, jinn.EncodeTunnelPayload(id, nil))
	}
}

func (m *clientTunnelMux) closeAll() {
	m.mu.Lock()
	m.closed = true
	list := make([]*clientTunnelStream, 0, len(m.streams))
	for id, s := range m.streams {
		list = append(list, s)
		delete(m.streams, id)
	}
	m.mu.Unlock()
	for _, s := range list {
		s.closeLocal()
	}
	m.wg.Wait()
}

type clientTunnelStream struct {
	id     uint32
	mux    *clientTunnelMux
	conn   net.Conn
	ctx    context.Context
	cancel context.CancelFunc
	openCh chan error

	openOnce   sync.Once
	mu         sync.Mutex
	closed     bool
	sendWindow int64
	recvBuf    bytes.Buffer
	remoteEOF  bool
	winNotify  chan struct{}
	recvNotify chan struct{}
}

func (s *clientTunnelStream) signalOpen(err error) {
	s.openOnce.Do(func() { s.openCh <- err })
}

func (s *clientTunnelStream) closeLocal() bool {
	s.mu.Lock()
	was := s.closed
	s.closed = true
	s.mu.Unlock()
	s.signalOpen(errors.New("tunnel closed"))
	s.cancel()
	select {
	case s.winNotify <- struct{}{}:
	default:
	}
	select {
	case s.recvNotify <- struct{}{}:
	default:
	}
	_ = s.conn.Close()
	return was
}

func (s *clientTunnelStream) pushRecv(data []byte) bool {
	s.mu.Lock()
	if s.closed || s.remoteEOF {
		s.mu.Unlock()
		return true
	}
	if s.recvBuf.Len()+len(data) > maxClientRecvBuf {
		s.mu.Unlock()
		return false
	}
	_, _ = s.recvBuf.Write(data)
	s.mu.Unlock()
	select {
	case s.recvNotify <- struct{}{}:
	default:
	}
	return true
}

func (s *clientTunnelStream) markRemoteEOF() {
	s.mu.Lock()
	s.remoteEOF = true
	s.mu.Unlock()
	select {
	case s.recvNotify <- struct{}{}:
	default:
	}
}

func (s *clientTunnelStream) addSendWindow(delta uint32) {
	s.mu.Lock()
	s.sendWindow += int64(delta)
	s.mu.Unlock()
	select {
	case s.winNotify <- struct{}{}:
	default:
	}
}

func (s *clientTunnelStream) pumpToLocal() {
	var pendingCredit uint32
	chunk := make([]byte, jinn.TunnelMaxChunk)
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		if s.recvBuf.Len() == 0 {
			if s.remoteEOF {
				s.mu.Unlock()
				if cw, ok := s.conn.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
				return
			}
			s.mu.Unlock()
			select {
			case <-s.recvNotify:
				continue
			case <-s.ctx.Done():
				return
			}
		}
		n, _ := s.recvBuf.Read(chunk)
		s.mu.Unlock()
		if _, err := s.conn.Write(chunk[:n]); err != nil {
			s.mux.abortStream(s.id, s, true)
			return
		}
		pendingCredit += uint32(n)
		if pendingCredit >= jinn.TunnelWindowStep {
			if err := s.mux.send(jinn.TunnelWindow, jinn.EncodeTunnelWindowPayload(s.id, pendingCredit)); err != nil {
				s.mux.abortStream(s.id, s, false)
				return
			}
			pendingCredit = 0
		}
	}
}

func (s *clientTunnelStream) pumpFromLocal() {
	buf := make([]byte, jinn.TunnelMaxChunk)
	for {
		n, err := s.conn.Read(buf)
		if n > 0 {
			data := buf[:n]
			for len(data) > 0 {
				allowed, ok := s.takeSendWindow(len(data))
				if !ok {
					return
				}
				if werr := s.mux.send(jinn.TunnelData, jinn.EncodeTunnelPayload(s.id, data[:allowed])); werr != nil {
					s.mux.abortStream(s.id, s, false)
					return
				}
				data = data[allowed:]
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = s.mux.send(jinn.TunnelCloseWrite, jinn.EncodeTunnelPayload(s.id, nil))
			} else {
				s.mux.abortStream(s.id, s, true)
			}
			return
		}
	}
}

func (s *clientTunnelStream) takeSendWindow(want int) (int, bool) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return 0, false
		}
		if s.sendWindow > 0 {
			n := want
			if int64(n) > s.sendWindow {
				n = int(s.sendWindow)
			}
			s.sendWindow -= int64(n)
			s.mu.Unlock()
			return n, true
		}
		s.mu.Unlock()
		select {
		case <-s.winNotify:
		case <-s.ctx.Done():
			return 0, false
		}
	}
}
