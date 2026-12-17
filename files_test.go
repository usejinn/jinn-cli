package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCLIFilesAndGapClosures(t *testing.T) {
	var (
		mu          sync.Mutex
		files       = map[string][]byte{"/workspace/hello.txt": []byte("hello from vm\n")}
		lastPatch   map[string]any
		lastPublish map[string]any
		cancelled   string
		beforeSeen  string
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && (r.URL.Path == "/v1/machines/my-box/files" || r.URL.Path == "/v1/runs/run_0123456789abcdef01234567/files"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"ticket": "tkt_1", "relay_url": srv.URL + "/files"})
		case r.Method == "POST" && r.URL.Path == "/files/sessions":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "fs_1", "idle_seconds": 300})
		case r.Method == "DELETE" && r.URL.Path == "/files/sessions":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/files/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"entries": []map[string]any{
					{"name": "hello.txt", "type": "file", "size": 14},
					{"name": "src", "type": "directory"},
				},
			})
		case r.URL.Path == "/files/raw":
			p := r.URL.Query().Get("path")
			if r.Method == "PUT" {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				if _, ok := files[p]; ok && r.URL.Query().Get("overwrite") != "1" {
					mu.Unlock()
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "already_exists", "message": "exists"}})
					return
				}
				files[p] = b
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mu.Lock()
			data, ok := files[p]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(data))
		case r.Method == "GET" && (r.URL.Path == "/v1/machines/my-box" || r.URL.Path == "/v1/machines/mch_1"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "mch_1", "slug": "my-box", "state": "running", "size": "m", "idle_minutes": 10,
				"active_run": "run_0123456789abcdef01234567",
			})
		case r.Method == "POST" && r.URL.Path == "/v1/machines/my-box/start":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "mch_1", "slug": "my-box", "state": "starting"})
		case r.Method == "PATCH" && r.URL.Path == "/v1/machines/my-box":
			mu.Lock()
			lastPatch = map[string]any{}
			_ = json.NewDecoder(r.Body).Decode(&lastPatch)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "mch_1", "slug": "my-box", "state": "stopped", "size": "l", "idle_minutes": 15})
		case r.Method == "GET" && r.URL.Path == "/v1/runs/run_0123456789abcdef01234567":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "run_0123456789abcdef01234567", "machine": "mch_1", "state": "running"})
		case r.Method == "GET" && r.URL.Path == "/v1/runs/run_0123456789abcdef01234567/commands":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": "running", "sequence": 3,
				"commands": []map[string]any{{"id": "cmd_1", "kind": "bash", "state": "running", "source": "caller", "sequence": 3}},
			})
		case r.Method == "POST" && r.URL.Path == "/v1/runs/run_0123456789abcdef01234567/commands/cmd_1/cancel":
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
				"runs": []map[string]any{{"id": "run_0123456789abcdef01234567", "machine": "mch_1", "state": "running"}},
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

	// 1. jinn files ls / cat / put / get / cp on machine & run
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
	if err != nil || !strings.Contains(out, "run_0123456789abcdef01234567") {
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
