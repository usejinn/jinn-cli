package main

import (
	"bytes"
	"context"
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
	// Fake tunnel relay that echoes any opened stream back to the client.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ctx := r.Context()
		for {
			_, msg, err := ws.Read(ctx)
			if err != nil {
				return
			}
			kind, sid, payload, err := jinn.DecodeTunnelFrame(msg)
			if err != nil {
				return
			}
			switch kind {
			case jinn.TunnelOpen:
				_ = ws.Write(ctx, websocket.MessageBinary, jinn.EncodeTunnelFrame(jinn.TunnelOpenOK, sid, nil))
			case jinn.TunnelData:
				_ = ws.Write(ctx, websocket.MessageBinary, jinn.EncodeTunnelFrame(jinn.TunnelData, sid, payload))
			case jinn.TunnelCloseWrite:
				_ = ws.Write(ctx, websocket.MessageBinary, jinn.EncodeTunnelFrame(jinn.TunnelCloseWrite, sid, nil))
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
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/tunnel?ticket=tkt_test"
	go func() {
		done <- runTunnel(ctx, "my-box", wsURL, []tunnelPortSpec{{BindHost: "127.0.0.1", LocalPort: localPort, RemotePort: 3000}}, &out, &errOut)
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

	want := "hello over jinn tunnel"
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
