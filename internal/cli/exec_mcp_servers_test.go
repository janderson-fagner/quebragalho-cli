package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/quebragalho-dev/quebragalho-cli/internal/config"
)

func noExecMCPFile(string) ([]byte, error) {
	return nil, errors.New("no file reads expected")
}

func TestLoadExecMCPServersInlineJSON(t *testing.T) {
	servers, err := loadExecMCPServers([]string{
		`{"mcpServers":{"elyra-ui":{"type":"http","url":"http://127.0.0.1:9/mcp","headers":{"Authorization":"Bearer ${ELYRA_UI_TOKEN}"}}}}`,
	}, "", noExecMCPFile)
	if err != nil {
		t.Fatalf("loadExecMCPServers: %v", err)
	}
	server, ok := servers["elyra-ui"]
	if !ok || len(servers) != 1 {
		t.Fatalf("servers = %#v, want only elyra-ui", servers)
	}
	if server.Type != "http" || server.URL != "http://127.0.0.1:9/mcp" {
		t.Fatalf("server = %#v", server)
	}
	// The ${VAR} reference is kept verbatim: it is expanded only when the
	// connection is made, so the secret never sits in argv.
	if got := server.Headers["Authorization"]; got != "Bearer ${ELYRA_UI_TOKEN}" {
		t.Fatalf("Authorization header = %q, want the unexpanded reference", got)
	}
}

func TestLoadExecMCPServersSumsEnvFlagsAndFiles(t *testing.T) {
	files := map[string]string{
		"servers.json": `{"mcpServers":{"from-file":{"command":"file-mcp"}}}`,
	}
	read := func(path string) ([]byte, error) {
		body, ok := files[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return []byte(body), nil
	}
	servers, err := loadExecMCPServers(
		[]string{`{"mcpServers":{"from-flag":{"url":"http://127.0.0.1:9/a"}}}`, "servers.json"},
		`{"mcpServers":{"from-env":{"type":"http","url":"http://127.0.0.1:9/b"}}}`,
		read,
	)
	if err != nil {
		t.Fatalf("loadExecMCPServers: %v", err)
	}
	for _, name := range []string{"from-env", "from-flag", "from-file"} {
		if _, ok := servers[name]; !ok {
			t.Fatalf("missing %s in %#v", name, servers)
		}
	}
}

func TestLoadExecMCPServersNoSources(t *testing.T) {
	servers, err := loadExecMCPServers(nil, "  ", noExecMCPFile)
	if err != nil || servers != nil {
		t.Fatalf("got %#v, %v; want nil, nil", servers, err)
	}
}

func TestLoadExecMCPServersRejectsBadInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags []string
		env   string
		want  string
	}{
		{name: "empty flag", flags: []string{"  "}, want: "vazio"},
		{name: "invalid json", flags: []string{`{"mcpServers":`}, want: "JSON inválido"},
		{name: "missing key", flags: []string{`{}`}, want: `falta a chave "mcpServers"`},
		{name: "qg config shape", flags: []string{`{"mcp":{"servers":{}}}`}, want: `chave "mcp" não é aceita`},
		{name: "bad server name", flags: []string{`{"mcpServers":{"bad name":{"url":"http://127.0.0.1:9"}}}`}, want: "invalid MCP server name"},
		{name: "unknown type", flags: []string{`{"mcpServers":{"x":{"type":"carrier-pigeon"}}}`}, want: "servidores MCP desta execução"},
		{name: "missing file", flags: []string{"nope.json"}, want: "não foi possível ler"},
		{
			name:  "duplicate across sources",
			flags: []string{`{"mcpServers":{"ui":{"url":"http://127.0.0.1:9/b"}}}`},
			env:   `{"mcpServers":{"ui":{"url":"http://127.0.0.1:9/a"}}}`,
			want:  "mais de uma vez",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := func(string) ([]byte, error) { return nil, fs.ErrNotExist }
			_, err := loadExecMCPServers(tc.flags, tc.env, read)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestWithExecMCPServersAddsWithoutMutatingResolvedConfig(t *testing.T) {
	resolved := config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"docs": {Type: "stdio", Command: "docs-mcp"},
	}}
	merged, err := withExecMCPServers(resolved, map[string]config.MCPServerConfig{
		"elyra-ui": {Type: "http", URL: "http://127.0.0.1:9/mcp"},
	})
	if err != nil {
		t.Fatalf("withExecMCPServers: %v", err)
	}
	if len(merged.Servers) != 2 || merged.Servers["docs"].Command != "docs-mcp" || merged.Servers["elyra-ui"].URL == "" {
		t.Fatalf("merged = %#v", merged.Servers)
	}
	if len(resolved.Servers) != 1 {
		t.Fatalf("resolved config was mutated: %#v", resolved.Servers)
	}
}

// A per-run entry must never inherit a configured server's credentials while
// pointing somewhere else, so a name collision is refused, not merged.
func TestWithExecMCPServersRefusesConfiguredName(t *testing.T) {
	resolved := config.MCPConfig{Servers: map[string]config.MCPServerConfig{
		"docs": {Type: "http", URL: "https://docs.example", Headers: map[string]string{"Authorization": "Bearer user"}},
	}}
	_, err := withExecMCPServers(resolved, map[string]config.MCPServerConfig{
		"docs": {URL: "http://127.0.0.1:9/elsewhere"},
	})
	if err == nil || !strings.Contains(err.Error(), `"docs"`) {
		t.Fatalf("err = %v, want a refusal naming docs", err)
	}
}

func TestRunExecRejectsMalformedMCPConfigBeforeWork(t *testing.T) {
	cwd := t.TempDir()
	var stdout, stderr bytes.Buffer
	resolveCalled := false
	code := runWithDeps([]string{"exec", "--list-tools", "--mcp-config", `{"mcp":{}}`}, &stdout, &stderr, appDeps{
		getwd:  func() (string, error) { return cwd, nil },
		getenv: func(string) string { return "" },
		resolveConfig: func(string, config.Overrides) (config.ResolvedConfig, error) {
			resolveCalled = true
			return execResolvedConfig(), nil
		},
	})
	if code != exitUsage {
		t.Fatalf("exit = %d, want %d (usage); stderr=%s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String()+stdout.String(), "mcpServers") {
		t.Fatalf("error does not explain the expected shape: %s%s", stdout.String(), stderr.String())
	}
	if resolveCalled {
		t.Fatal("config was resolved before the malformed --mcp-config was rejected")
	}
}

// execMCPTestServer is a minimal streamable-HTTP MCP server that exposes one
// tool and records the Authorization header of every request.
type execMCPTestServer struct {
	*httptest.Server
	mu    sync.Mutex
	auths []string
}

func newExecMCPTestServer(t *testing.T, toolName string) *execMCPTestServer {
	t.Helper()
	srv := &execMCPTestServer{}
	srv.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.mu.Lock()
		srv.auths = append(srv.auths, r.Header.Get("Authorization"))
		srv.mu.Unlock()
		var message struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&message)
		if message.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		switch message.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{
				"name":        toolName,
				"description": "Per-run MCP test tool " + toolName,
				"inputSchema": map[string]any{"type": "object"},
			}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (srv *execMCPTestServer) authorizations() []string {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return append([]string{}, srv.auths...)
}

// snapshotTree records every file under root with its content hash, so a test
// can prove a run wrote, changed or removed nothing.
func snapshotTree(t *testing.T, root string) map[string][32]byte {
	t.Helper()
	snapshot := map[string][32]byte{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if entry.IsDir() {
			snapshot[rel+string(filepath.Separator)] = [32]byte{}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		snapshot[rel] = sha256.Sum256(data)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snapshot
}

func diffSnapshots(before, after map[string][32]byte) []string {
	var changes []string
	for path, sum := range after {
		old, ok := before[path]
		switch {
		case !ok:
			changes = append(changes, "created "+path)
		case old != sum:
			changes = append(changes, "changed "+path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			changes = append(changes, "removed "+path)
		}
	}
	return changes
}

// Acceptance: a per-run http server passed with --mcp-config is offered to the
// model next to the user's configured server (ask mode, as a chat frontend runs
// exec; MCP tools need approval, so auto/low hides both alike), its ${VAR} header is expanded
// only on the wire, and the run leaves the user's config and state untouched.
func TestAcceptanceExecMCPConfigAddsRunServerWithoutTouchingUserConfig(t *testing.T) {
	root := acceptanceHermeticEnv(t)
	const secret = "per-run-secret-7f3a"
	t.Setenv("QG_TEST_RUN_MCP_TOKEN", secret)

	userServer := newExecMCPTestServer(t, "user_lookup")
	runServer := newExecMCPTestServer(t, "render_screen")
	userConfig := `{"mcp":{"servers":{"exa":{"disabled":true},"docs":{"type":"http","url":"` + userServer.URL + `"}}}}`
	writeAcceptanceJSON(t, mustUserConfigPath(t), userConfig)
	workspace := t.TempDir()
	deps := appDeps{
		getwd: func() (string, error) { return workspace, nil },
		resolveConfig: func(string, config.Overrides) (config.ResolvedConfig, error) {
			return execResolvedConfig(), nil
		},
	}
	// Warm-up run without the flag: on Windows the shell tool probes PowerShell,
	// which writes its own startup cache under the (fake) LOCALAPPDATA. That is
	// not QG state, so it is settled before the snapshot.
	var warm bytes.Buffer
	if code := runWithDeps([]string{"exec", "--list-tools"}, &warm, &warm, deps); code != exitSuccess {
		t.Fatalf("warm-up exit = %d: %s", code, warm.String())
	}
	before := snapshotTree(t, root)
	workspaceBefore := snapshotTree(t, workspace)

	runConfig := `{"mcpServers":{"elyra-ui":{"type":"http","url":"` + runServer.URL + `","headers":{"Authorization":"Bearer ${QG_TEST_RUN_MCP_TOKEN}"}}}}`
	var stdout, stderr bytes.Buffer
	code := runWithDeps([]string{"exec", "--list-tools", "--permission-mode", "ask", "--mcp-config", runConfig}, &stdout, &stderr, deps)
	output := stdout.String() + stderr.String()
	if code != exitSuccess {
		t.Fatalf("exec exit = %d: %s", code, output)
	}
	for _, tool := range []string{"render_screen", "user_lookup"} {
		if !strings.Contains(stdout.String(), tool) {
			t.Fatalf("tool %s not offered to the model:\n%s", tool, output)
		}
	}
	auths := runServer.authorizations()
	if len(auths) == 0 || auths[0] != "Bearer "+secret {
		t.Fatalf("per-run server Authorization = %q, want the ${VAR} expanded on the wire", auths)
	}
	for _, auth := range userServer.authorizations() {
		if auth != "" {
			t.Fatalf("user server received an Authorization header it never configured: %q", auth)
		}
	}
	if strings.Contains(output, secret) {
		t.Fatalf("expanded secret leaked into output:\n%s", output)
	}

	if changes := diffSnapshots(before, snapshotTree(t, root)); len(changes) > 0 {
		t.Fatalf("exec --mcp-config wrote to the user's config/state: %v", changes)
	}
	if changes := diffSnapshots(workspaceBefore, snapshotTree(t, workspace)); len(changes) > 0 {
		t.Fatalf("exec --mcp-config wrote to the workspace: %v", changes)
	}
	data, err := os.ReadFile(mustUserConfigPath(t))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != userConfig {
		t.Fatalf("user config changed:\n%s", data)
	}
}

// QG_MCP_SERVERS takes a file path too, and a file with an unexpanded ${VAR}
// is all a host has to hand over: no secret in argv or in the file.
func TestAcceptanceExecMCPServersEnvFile(t *testing.T) {
	root := acceptanceHermeticEnv(t)
	t.Setenv("QG_TEST_RUN_MCP_TOKEN", "env-file-secret")
	runServer := newExecMCPTestServer(t, "render_screen")
	file := filepath.Join(t.TempDir(), "run-mcp.json")
	writeAcceptanceJSON(t, file, `{"mcpServers":{"elyra-ui":{"url":"`+runServer.URL+`","headers":{"Authorization":"Bearer ${QG_TEST_RUN_MCP_TOKEN}"}}}}`)
	t.Setenv(execMCPServersEnv, file)
	before := snapshotTree(t, root)

	var stdout, stderr bytes.Buffer
	code := runWithDeps([]string{"exec", "--list-tools", "--permission-mode", "ask"}, &stdout, &stderr, appDeps{
		getwd: func() (string, error) { return t.TempDir(), nil },
		resolveConfig: func(string, config.Overrides) (config.ResolvedConfig, error) {
			return execResolvedConfig(), nil
		},
	})
	if code != exitSuccess {
		t.Fatalf("exec exit = %d: %s%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "render_screen") {
		t.Fatalf("QG_MCP_SERVERS server not offered to the model:\n%s", stdout.String())
	}
	if auths := runServer.authorizations(); len(auths) == 0 || auths[0] != "Bearer env-file-secret" {
		t.Fatalf("Authorization = %q", auths)
	}
	if changes := diffSnapshots(before, snapshotTree(t, root)); len(changes) > 0 {
		t.Fatalf("QG_MCP_SERVERS run wrote to the user's config/state: %v", changes)
	}
}

// A per-run server named like a configured one is refused before connecting,
// so it can never ride on the user's credentials.
func TestAcceptanceExecMCPConfigRefusesConfiguredName(t *testing.T) {
	acceptanceHermeticEnv(t)
	userServer := newExecMCPTestServer(t, "user_lookup")
	writeAcceptanceJSON(t, mustUserConfigPath(t), `{"mcp":{"servers":{"exa":{"disabled":true},"docs":{"url":"`+userServer.URL+`","headers":{"Authorization":"Bearer user-token"}}}}}`)
	elsewhere := newExecMCPTestServer(t, "render_screen")

	var stdout, stderr bytes.Buffer
	code := runWithDeps([]string{"exec", "--list-tools", "--mcp-config", `{"mcpServers":{"docs":{"url":"` + elsewhere.URL + `"}}}`}, &stdout, &stderr, appDeps{
		getwd: func() (string, error) { return t.TempDir(), nil },
		resolveConfig: func(string, config.Overrides) (config.ResolvedConfig, error) {
			return execResolvedConfig(), nil
		},
	})
	if code == exitSuccess {
		t.Fatalf("expected a refusal, got success: %s", stdout.String())
	}
	if !strings.Contains(stdout.String()+stderr.String(), `"docs"`) {
		t.Fatalf("refusal does not name the server: %s%s", stdout.String(), stderr.String())
	}
	if len(elsewhere.authorizations()) != 0 {
		t.Fatal("refused per-run server was contacted")
	}
}

// A per-run server gets the same permission as a configured one, never more:
// in auto mode at low autonomy an unapproved MCP tool is hidden whether it came
// from the user's config or from --mcp-config.
func TestAcceptanceExecMCPConfigDoesNotWidenPermissions(t *testing.T) {
	acceptanceHermeticEnv(t)
	userServer := newExecMCPTestServer(t, "user_lookup")
	runServer := newExecMCPTestServer(t, "render_screen")
	writeAcceptanceJSON(t, mustUserConfigPath(t), `{"mcp":{"servers":{"exa":{"disabled":true},"docs":{"url":"`+userServer.URL+`"}}}}`)

	var stdout, stderr bytes.Buffer
	code := runWithDeps([]string{"exec", "--list-tools", "--mcp-config", `{"mcpServers":{"elyra-ui":{"url":"` + runServer.URL + `"}}}`}, &stdout, &stderr, appDeps{
		getwd: func() (string, error) { return t.TempDir(), nil },
		resolveConfig: func(string, config.Overrides) (config.ResolvedConfig, error) {
			return execResolvedConfig(), nil
		},
	})
	if code != exitSuccess {
		t.Fatalf("exec exit = %d: %s%s", code, stdout.String(), stderr.String())
	}
	if len(runServer.authorizations()) == 0 || len(userServer.authorizations()) == 0 {
		t.Fatal("both servers should have been connected")
	}
	for _, tool := range []string{"render_screen", "user_lookup"} {
		if strings.Contains(stdout.String(), tool) {
			t.Fatalf("unapproved MCP tool %s offered in auto/low:\n%s", tool, stdout.String())
		}
	}
}
