package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	jinn "usejinn.com/go"
)

func TestParseTunnelPortSpec(t *testing.T) {
	cases := []struct {
		raw, def string
		want     tunnelPortSpec
		wantErr  bool
	}{
		{"3000", "127.0.0.1", tunnelPortSpec{BindHost: "127.0.0.1", LocalPort: 3000, RemotePort: 3000}, false},
		{"8080:3000", "127.0.0.1", tunnelPortSpec{BindHost: "127.0.0.1", LocalPort: 8080, RemotePort: 3000}, false},
		{"0:3000", "127.0.0.1", tunnelPortSpec{BindHost: "127.0.0.1", LocalPort: 0, RemotePort: 3000}, false},
		{"0.0.0.0:8080:3000", "127.0.0.1", tunnelPortSpec{BindHost: "0.0.0.0", LocalPort: 8080, RemotePort: 3000}, false},
		{"0", "127.0.0.1", tunnelPortSpec{}, true},
		{"3000:0", "127.0.0.1", tunnelPortSpec{}, true},
		{"70000", "127.0.0.1", tunnelPortSpec{}, true},
		{"abc", "127.0.0.1", tunnelPortSpec{}, true},
	}
	for _, tc := range cases {
		got, err := parseTunnelPortSpec(tc.raw, tc.def)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseTunnelPortSpec(%q): expected error, got %+v", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("parseTunnelPortSpec(%q) = %+v, %v; want %+v", tc.raw, got, err, tc.want)
		}
	}
}

func TestRunTunnelRoundTrip(t *testing.T) {
	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostPubStr, err := jinn.FormatEd25519HostPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}
	cPriv, cPubB64, err := jinn.NewE2EKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	cPubKey, err := jinn.DecodeE2EPublicKey(cPubB64)
	if err != nil {
		t.Fatal(err)
	}
	const runID = "run_0123456789abcdef01234567"
	const ticketID = "tkt_0123456789abcdef01234567"

	// Fake E2E tunnel guest served over real coder/websocket (verifies stdlib wsClient <-> coder/websocket interop!).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := r.Context()
		hello, ch, err := jinn.GuestE2EHandshake(hostPriv, "tunnel", runID, ticketID, cPubKey)
		if err != nil {
			return
		}
		if err := ws.Write(ctx, websocket.MessageBinary, hello); err != nil {
			return
		}
		send := func(kind byte, payload []byte) {
			wire, err := ch.Seal(kind, payload)
			if err == nil {
				_ = ws.Write(ctx, websocket.MessageBinary, wire)
			}
		}
		for {
			_, wire, err := ws.Read(ctx)
			if err != nil {
				return
			}
			kind, body, err := ch.Open(wire)
			if err != nil {
				return
			}
			sid, payload, err := jinn.DecodeTunnelPayload(body)
			if err != nil {
				return
			}
			switch kind {
			case jinn.TunnelOpen:
				send(jinn.TunnelOpenOK, jinn.EncodeTunnelPayload(sid, nil))
			case jinn.TunnelData:
				send(jinn.TunnelData, jinn.EncodeTunnelPayload(sid, payload))
			case jinn.TunnelCloseWrite:
				send(jinn.TunnelCloseWrite, jinn.EncodeTunnelPayload(sid, nil))
			}
		}
	}))
	defer srv.Close()

	// Pick a free local port.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	localPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out, errOut bytes.Buffer
	done := make(chan error, 1)
	ticket := jinn.TunnelTicket{
		Ticket:        ticketID,
		RelayURL:      "ws" + strings.TrimPrefix(srv.URL, "http") + "/pipe",
		HostPublicKey: hostPubStr,
		Run:           runID,
	}
	go func() {
		done <- runTunnel(ctx, "my-box", ticket, cPriv, []tunnelPortSpec{{BindHost: "127.0.0.1", LocalPort: localPort, RemotePort: 3000}}, &out, &errOut)
	}()

	// Wait until local listener is accepting connections.
	var conn net.Conn
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var derr error
		conn, derr = net.DialTimeout("tcp", (&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: localPort}).String(), 200*time.Millisecond)
		if derr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if conn == nil {
		t.Fatal("could not connect to local tunnel listener")
	}

	want := "hello over e2e jinn tunnel"
	if _, err := io.WriteString(conn, want); err != nil {
		t.Fatal(err)
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("got %q, want %q", string(got), want)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runTunnel returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runTunnel did not exit on cancel")
	}
}
