package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	jinn "usejinn.com/go"
)

func TestCLIFilesAndGapClosures(t *testing.T) {
	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostPubStr, err := jinn.FormatEd25519HostPublicKey(hostPub)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		tickets     = map[string]string{}
		tktSeq      atomic.Int32
		files       = map[string][]byte{"/workspace/hello.txt": []byte("hello from vm\n")}
		lastPatch   map[string]any
		lastPublish map[string]any
		cancelled   string
		beforeSeen  string
	)
	const runID = "run_0123456789abcdef01234567"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && (r.URL.Path == "/v1/machines/my-box/files" || r.URL.Path == "/v1/runs/"+runID+"/files"):
			var req jinn.FilesRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			tkt := fmt.Sprintf("tkt_%024d", tktSeq.Add(1))
			mu.Lock()
			tickets[tkt] = req.ClientPublicKey
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(jinn.FilesTicket{
				Ticket:        tkt,
				RelayURL:      "ws" + strings.TrimPrefix(srv.URL, "http") + "/pipe",
				HostPublicKey: hostPubStr,
				Run:           runID,
			})
		case r.URL.Path == "/pipe":
			tkt := r.URL.Query().Get("ticket")
			mu.Lock()
			cPubStr := tickets[tkt]
			mu.Unlock()
			cPub, err := jinn.DecodeE2EPublicKey(cPubStr)
			if err != nil {
				http.Error(w, "bad ticket", http.StatusUnauthorized)
				return
			}
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			ctx := r.Context()
			hello, ch, err := jinn.GuestE2EHandshake(hostPriv, "files", runID, tkt, cPub)
			if err != nil {
				return
			}
			if err := ws.Write(ctx, websocket.MessageBinary, hello); err != nil {
				return
			}
			send := func(kind byte, reqID uint32, body []byte) {
				p := make([]byte, 4+len(body))
				binary.BigEndian.PutUint32(p[0:4], reqID)
				copy(p[4:], body)
				if wire, err := ch.Seal(kind, p); err == nil {
					_ = ws.Write(ctx, websocket.MessageBinary, wire)
				}
			}
			sendResp := func(reqID uint32, resp jinn.FileRPCResponse) {
				b, _ := json.Marshal(resp)
				send(jinn.FileFrameResp, reqID, b)
			}
			sendData := func(reqID uint32, eof bool, data []byte) {
				b := make([]byte, 1+len(data))
				if eof {
					b[0] = jinn.FileDataFlagEOF
				}
				copy(b[1:], data)
				send(jinn.FileFrameData, reqID, b)
			}
			pendingWrites := map[uint32]*struct {
				path      string
				overwrite bool
				buf       bytes.Buffer
			}{}
			for {
				_, wire, err := ws.Read(ctx)
				if err != nil {
					return
				}
				kind, payload, err := ch.Open(wire)
				if err != nil || len(payload) < 4 {
					return
				}
				reqID := binary.BigEndian.Uint32(payload[0:4])
				body := payload[4:]
				if kind == jinn.FileFrameReq {
					var req jinn.FileRPCRequest
					_ = json.Unmarshal(body, &req)
					switch req.Op {
					case "list":
						sendResp(reqID, jinn.FileRPCResponse{
							OK: true,
							Entries: []jinn.RemoteFileEntry{
								{Name: "hello.txt", Type: "file", Size: 14},
								{Name: "src", Type: "directory"},
							},
						})
					case "read":
						mu.Lock()
						data, ok := files[req.Path]
						mu.Unlock()
						if !ok {
							sendResp(reqID, jinn.FileRPCResponse{Status: 404, Code: "not_found", Error: "missing"})
							continue
						}
						sendResp(reqID, jinn.FileRPCResponse{OK: true, Size: int64(len(data))})
						sendData(reqID, true, data)
					case "write":
						mu.Lock()
						_, exists := files[req.Path]
						mu.Unlock()
						if exists && !req.Overwrite {
							sendResp(reqID, jinn.FileRPCResponse{Status: 409, Code: "already_exists", Error: "exists"})
							continue
						}
						pendingWrites[reqID] = &struct {
							path      string
							overwrite bool
							buf       bytes.Buffer
						}{path: req.Path, overwrite: req.Overwrite}
					}
				} else if kind == jinn.FileFrameData && len(body) >= 1 {
					pw := pendingWrites[reqID]
					if pw == nil {
						continue
					}
					pw.buf.Write(body[1:])
					if body[0]&jinn.FileDataFlagEOF != 0 {
						delete(pendingWrites, reqID)
						mu.Lock()
						files[pw.path] = append([]byte(nil), pw.buf.Bytes()...)
						mu.Unlock()
						sendResp(reqID, jinn.FileRPCResponse{OK: true, Path: pw.path, Bytes: int64(pw.buf.Len())})
					}
				}
			}
		case r.Method == "GET" && (r.URL.Path == "/v1/machines/my-box" || r.URL.Path == "/v1/machines/mch_1"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "mch_1", "slug": "my-box", "state": "running", "size": "m", "idle_minutes": 10,
				"active_run": runID,
			})
		case r.Method == "POST" && r.URL.Path == "/v1/machines/my-box/start":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "mch_1", "slug": "my-box", "state": "starting"})
		case r.Method == "PATCH" && r.URL.Path == "/v1/machines/my-box":
			mu.Lock()
			lastPatch = map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&lastPatch)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "mch_1", "slug": "my-box", "state": "stopped", "size": "l", "idle_minutes": 15})
		case r.Method == "GET" && r.URL.Path == "/v1/runs/"+runID:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": runID, "machine": "mch_1", "state": "running"})
		case r.Method == "GET" && r.URL.Path == "/v1/runs/"+runID+"/commands":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": "running", "sequence": 3,
				"commands": []map[string]any{{"id": "cmd_1", "kind": "bash", "state": "running", "source": "caller", "sequence": 3}},
			})
		case r.Method == "POST" && r.URL.Path == "/v1/runs/"+runID+"/commands/cmd_1/cancel":
			mu.Lock()
			cancelled = "cmd_1"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cmd_1", "state": "cancelled"})
		case r.Method == "GET" && r.URL.Path == "/v1/functions":
			_ = json.NewEncoder(w).Encode(map[string]any{"functions": []map[string]any{{"id": "fnc_1", "name": "demo", "latest": 1}}})
		case r.Method == "GET" && r.URL.Path == "/v1/functions/fnc_1":
			_ = json.NewEncoder(w).Encode(map[string]any{"function": map[string]any{"id": "fnc_1", "name": "demo", "latest": 1}, "versions": []any{}})
		case r.Method == "POST" && r.URL.Path == "/v1/functions/fnc_1/versions":
			mu.Lock()
			lastPublish = map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&lastPublish)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"function": "fnc_1", "version": 2, "external_reference": lastPublish["external_reference"]})
		case r.Method == "GET" && r.URL.Path == "/v1/images/img_1":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "img_1", "bytes": 100, "disk_bytes": 1000})
		case r.Method == "GET" && r.URL.Path == "/v1/tools":
			_ = json.NewEncoder(w).Encode(map[string]any{"tools": []map[string]any{{"name": "bash", "description": "run bash"}}})
		case r.Method == "GET" && r.URL.Path == "/v1/webhooks/public-key":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []string{"whpk_demo"}})
		case r.Method == "GET" && r.URL.Path == "/v1/runs":
			mu.Lock()
			beforeSeen = r.URL.Query().Get("before")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"runs": []map[string]any{{"id": runID, "machine": "mch_1", "state": "running"}},
				"next": "cur_2",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("JINN_API", srv.URL)
	t.Setenv("JINN_KEY", "jinn_test")
	t.Setenv("MY_SECRET", "top-secret-val")
	ctx := context.Background()

	// 1. jinn files ls / cat / put / get / cp on machine & run (E2E encrypted)
	out, err := stdout(t, func() error { return filesCmd(ctx, []string{"ls", "my-box"}) })
	if err != nil || !strings.Contains(out, "hello.txt") || !strings.Contains(out, "src/") {
		t.Fatalf("files ls: %q %v", out, err)
	}
	out, err = stdout(t, func() error { return filesCmd(ctx, []string{"cat", "my-box", "hello.txt"}) })
	if err != nil || out != "hello from vm\n" {
		t.Fatalf("files cat: %q %v", out, err)
	}
	dir := t.TempDir()
	local := filepath.Join(dir, "up.txt")
	_ = os.WriteFile(local, []byte("uploaded\n"), 0o644)
	if _, err := stdout(t, func() error { return cp(ctx, []string{local, "my-box:sub/up.txt"}) }); err != nil {
		t.Fatalf("cp up: %v", err)
	}
	down := filepath.Join(dir, "down.txt")
	if _, err := stdout(t, func() error { return cp(ctx, []string{"my-box:sub/up.txt", down}) }); err != nil {
		t.Fatalf("cp down: %v", err)
	}
	if b, _ := os.ReadFile(down); string(b) != "uploaded\n" {
		t.Fatalf("downloaded = %q", b)
	}

	// 2. Machine resolution for show, commands, command cancel
	out, err = stdout(t, func() error { return show(ctx, []string{"my-box"}) })
	if err != nil || !strings.Contains(out, runID) {
		t.Fatalf("show machine: %q %v", out, err)
	}
	out, err = stdout(t, func() error { return commandsCmd(ctx, []string{"my-box"}) })
	if err != nil || !strings.Contains(out, "cmd_1") {
		t.Fatalf("commands machine: %q %v", out, err)
	}
	if _, err := stdout(t, func() error { return commandCmd(ctx, []string{"cancel", "my-box", "cmd_1"}) }); err != nil || cancelled != "cmd_1" {
		t.Fatalf("command cancel: %v cancelled=%q", err, cancelled)
	}

	// 3. machine update with --setup, --secret, and explicit empty --webhook
	if _, err := stdout(t, func() error {
		return machineUpdate(ctx, []string{"my-box", "--size", "l", "--webhook", "", "--setup", "apt update", "--secret", "MY_SECRET"})
	}); err != nil {
		t.Fatalf("machineUpdate: %v", err)
	}
	if lastPatch["webhook"] != "" || len(lastPatch["setup"].([]any)) != 1 || len(lastPatch["environment"].([]any)) != 1 {
		t.Fatalf("unexpected patch: %+v", lastPatch)
	}
	// machine start --wait
	out, err = stdout(t, func() error { return machineStart(ctx, []string{"my-box", "--wait"}) })
	if err != nil || !strings.Contains(out, "running") {
		t.Fatalf("machineStart --wait: %q %v", out, err)
	}

	// 4. function show, image show, tools, webhook-key, runs --before, publish external_reference
	out, err = stdout(t, func() error { return function(ctx, []string{"show", "demo"}) })
	if err != nil || !strings.Contains(out, "fnc_1") {
		t.Fatalf("function show: %q %v", out, err)
	}
	out, err = stdout(t, func() error { return image(ctx, []string{"show", "img_1"}) })
	if err != nil || !strings.Contains(out, "img_1") {
		t.Fatalf("image show: %q %v", out, err)
	}
	out, err = stdout(t, func() error { return toolsCmd(ctx) })
	if err != nil || !strings.Contains(out, "bash") {
		t.Fatalf("tools: %q %v", out, err)
	}
	out, err = stdout(t, func() error { return webhookKeyCmd(ctx) })
	if err != nil || strings.TrimSpace(out) != "whpk_demo" {
		t.Fatalf("webhook-key: %q %v", out, err)
	}
	out, err = stdout(t, func() error { return runs(ctx, []string{"--before", "cur_1"}) })
	if err != nil || beforeSeen != "cur_1" || !strings.Contains(out, "mch_1") {
		t.Fatalf("runs: %q before=%q err=%v", out, beforeSeen, err)
	}
	fnFile := filepath.Join(dir, "fn.json")
	_ = os.WriteFile(fnFile, []byte(`{"name":"demo","external_reference":"git-sha-123"}`), 0o644)
	if _, err := stdout(t, func() error { return publish(ctx, []string{fnFile}) }); err != nil || lastPublish["external_reference"] != "git-sha-123" {
		t.Fatalf("publish ref: %v body=%+v", err, lastPublish)
	}
}
