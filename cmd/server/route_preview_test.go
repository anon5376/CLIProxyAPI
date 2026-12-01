package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// Exercise the CLI and the public inference listener in separate processes with real config.
func TestRoutePreviewMatchesChatDispatch(t *testing.T) {
	const managementKey = "fixture-management-only"
	const upstreamKey = "fixture-account-only"
	var calls atomic.Int32
	type attempt struct {
		origin, path, model string
		accountOK           bool
	}
	observed := make(chan attempt, 4)
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		select {
		case observed <- attempt{"http://" + r.Host, r.URL.Path, ojson.GetBytes(body, "model").String(), r.Header.Get("Authorization") == "Bearer "+upstreamKey}:
		default:
			t.Error("unexpected additional upstream attempts")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","object":"chat.completion","model":"fixture-engine","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	})
	upstream := httptest.NewServer(record)
	defer upstream.Close()
	otherUpstream := httptest.NewServer(record)
	defer otherUpstream.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	dir := t.TempDir()
	path := writeTestServerConfig(t, dir, listener.Addr().(*net.TCPAddr).Port)
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	config = fmt.Appendf(config, `
api-keys:
  openai-compatibility:
    - name: fixture-route
      base-url: %q
      keys: [{api-key: %q}]
      models:
        - {name: fixture-engine, alias: friendly}
        - {name: shared-a, alias: shared}
        - {name: pool-a, alias: pooled}
        - {name: pool-b, alias: pooled}
    - name: other-route
      base-url: %q
      keys: [{api-key: fixture-other}]
      models: [{name: shared-b, alias: shared}]
`, upstream.URL+"/chosen", upstreamKey, otherUpstream.URL+"/other")
	if err = os.WriteFile(path, config, 0o600); err != nil {
		t.Fatal(err)
	}
	server, _, _ := newServerExitCommand(t, dir, "--config", path, "--local-model")
	server.Env = append(server.Env, "MANAGEMENT_PASSWORD="+managementKey)
	if err = server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	base := "http://" + address
	request := func(method, suffix, key, body string) (int, []byte, http.Header, error) {
		req, errReq := http.NewRequestWithContext(t.Context(), method, base+suffix, strings.NewReader(body))
		if errReq != nil {
			return 0, nil, nil, errReq
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, errDo := http.DefaultClient.Do(req)
		if errDo != nil {
			return 0, nil, nil, errDo
		}
		defer resp.Body.Close()
		data, errRead := io.ReadAll(resp.Body)
		return resp.StatusCode, data, resp.Header, errRead
	}
	for deadline := time.Now().Add(10 * time.Second); ; {
		code, data, _, _ := request("GET", "/v1/models", "test-server-exit-key", "")
		if code == 200 && strings.Contains(string(data), `"friendly"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fixture alias did not become available, HTTP %d", code)
		}
		time.Sleep(20 * time.Millisecond)
	}
	code, _, _, err := request("GET", "/v8/management/routing/preview?model=friendly", "test-server-exit-key", "")
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("expected management authentication challenge for inference key: HTTP %d, err=%v", code, err)
	}
	preview := func(alias string) (output, diagnostic string, exit int) {
		t.Helper()
		cmd, stdout, stderr := newServerExitCommand(t, dir, "route-preview", "--management-base-url", base, alias)
		cmd.Env = append(cmd.Env, "MANAGEMENT_PASSWORD="+managementKey)
		_ = cmd.Run()
		if cmd.ProcessState == nil {
			t.Fatal("could not run CLI")
		}
		if strings.Contains(stdout.String()+stderr.String(), upstreamKey) || strings.Contains(stdout.String()+stderr.String(), managementKey) {
			t.Fatal("preview disclosed a fixture credential")
		}
		return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
	}

	output, diagnostic, exit := preview("friendly")
	if exit != 0 {
		t.Fatalf("route-preview failed (exit %d): %s", exit, diagnostic)
	}
	route := ojson.Get(output, "routes.0")
	provider := route.Get("provider").String()
	model := route.Get("upstream_model").String()
	index := route.Get("auth_index").String()
	if ojson.Get(output, "requested_model").String() != "friendly" || ojson.Get(output, "routes.#").Int() != 1 ||
		provider != "openai-compatible-fixture-route" || model != "fixture-engine" || route.Get("upstream_origin").String() != upstream.URL || index == "" || ojson.Get(output, "deferred").String() != "" {
		t.Fatalf("wrong preview: %s", output)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("preview made %d upstream calls", n)
	}
	t.Logf("preview friendly -> %s/%s, upstream calls=0", provider, model)

	send := func(alias, expectedIndex string) attempt {
		t.Helper()
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"fixture prompt"}]}`, alias)
		code, _, headers, errReq := request("POST", "/v1/chat/completions", "test-server-exit-key", body)
		if errReq != nil || code != 200 {
			t.Fatalf("chat completion: HTTP %d, err=%v", code, errReq)
		}
		if expectedIndex != "" && !strings.Contains(headers.Get("X-CPA-TRACE-ID"), "-"+expectedIndex+"-") {
			t.Fatal("dispatch trace did not contain the predicted account index")
		}
		select {
		case got := <-observed:
			return got
		default:
			t.Fatal("successful request did not reach the fixture")
			return attempt{}
		}
	}
	got := send("friendly", index)
	if calls.Load() != 1 || got.origin != route.Get("upstream_origin").String() || got.model != model || got.path != "/chosen/chat/completions" || !got.accountOK {
		t.Fatalf("dispatch: calls=%d, attempt=%+v", calls.Load(), got)
	}
	t.Logf("chat HTTP 200 -> %s, model=%s, predicted account matched, upstream calls=1", got.path, got.model)

	output, diagnostic, exit = preview("missing-alias")
	if exit == 0 || output != "" || !strings.Contains(diagnostic, "missing-alias") || !strings.Contains(diagnostic, "/v1/models") || calls.Load() != 1 {
		t.Fatalf("unknown alias: exit=%d, stderr=%q, calls=%d", exit, diagnostic, calls.Load())
	}
	t.Logf("unknown alias: exit=%d, %s", exit, strings.TrimSpace(diagnostic))

	output, _, exit = preview("pooled")
	if exit != 0 || ojson.Get(output, "routes.#").Int() != 2 || ojson.Get(output, "deferred").String() == "" {
		t.Fatalf("pooled preview: %s", output)
	}
	if first := send("pooled", index); first.model != "pool-a" {
		t.Fatalf("preview advanced model rotation: first dispatch=%s", first.model)
	}

	first := send("shared", "")
	output, _, exit = preview("shared")
	if exit != 0 || ojson.Get(output, "routes.#").Int() != 2 || ojson.Get(output, "deferred").String() == "" {
		t.Fatalf("shared account preview: %s", output)
	}
	if second := send("shared", ""); second.path == first.path {
		t.Fatalf("expected the other account after preview, both requests reached %s", first.path)
	}
}
