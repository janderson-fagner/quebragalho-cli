package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/quebragalho-dev/quebragalho-cli/internal/config"
	"github.com/quebragalho-dev/quebragalho-cli/internal/mcp"
)

// execMCPServersEnv carries per-run MCP servers for qg exec, in the same shape
// as --mcp-config. It lets a host (an IDE, a chat frontend) attach its own
// server to one run without rewriting the user's config directory.
const execMCPServersEnv = "QG_MCP_SERVERS"

// loadExecMCPServers reads the per-run MCP servers from QG_MCP_SERVERS and
// every --mcp-config value. Each source is inline JSON (starts with "{") or a
// path to a JSON file, shaped as {"mcpServers": {"<name>": {...}}}. Nothing is
// written anywhere: the servers live only in this process.
//
// A name repeated across sources is refused rather than merged, so it is
// always clear which definition ran.
func loadExecMCPServers(flagValues []string, envValue string, readFile func(string) ([]byte, error)) (map[string]config.MCPServerConfig, error) {
	type source struct {
		label string
		value string
	}
	var sources []source
	if strings.TrimSpace(envValue) != "" {
		sources = append(sources, source{label: execMCPServersEnv, value: envValue})
	}
	for _, value := range flagValues {
		sources = append(sources, source{label: "--mcp-config", value: value})
	}
	if len(sources) == 0 {
		return nil, nil
	}

	servers := map[string]config.MCPServerConfig{}
	for _, src := range sources {
		parsed, err := parseExecMCPServerSource(src.label, src.value, readFile)
		if err != nil {
			return nil, err
		}
		for _, name := range sortedMCPServerNames(parsed) {
			if _, dup := servers[name]; dup {
				return nil, fmt.Errorf("%s: o servidor MCP %q aparece mais de uma vez nesta execução", src.label, name)
			}
			servers[name] = parsed[name]
		}
	}
	// Validate the whole set up front so a bad entry stops the run as a usage
	// error before any worktree, sandbox or server is touched.
	if _, err := mcp.NormalizeConfig(config.MCPConfig{Servers: servers}); err != nil {
		return nil, fmt.Errorf("servidores MCP desta execução: %w", err)
	}
	return servers, nil
}

func parseExecMCPServerSource(label string, value string, readFile func(string) ([]byte, error)) (map[string]config.MCPServerConfig, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, fmt.Errorf("%s está vazio: passe um JSON {\"mcpServers\": {...}} ou o caminho de um arquivo com ele", label)
	}
	data := []byte(trimmed)
	where := label
	if !strings.HasPrefix(trimmed, "{") {
		content, err := readFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%s: não foi possível ler %q: %w", label, trimmed, err)
		}
		data = content
		where = fmt.Sprintf("%s (%s)", label, trimmed)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("%s: JSON inválido: %w", where, err)
	}
	for key := range top {
		if key != "mcpServers" {
			return nil, fmt.Errorf("%s: chave %q não é aceita; use só {\"mcpServers\": {\"<nome>\": {...}}}", where, key)
		}
	}
	raw, ok := top["mcpServers"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("%s: falta a chave \"mcpServers\"", where)
	}
	var servers map[string]config.MCPServerConfig
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, fmt.Errorf("%s: \"mcpServers\" inválido: %w", where, err)
	}
	return servers, nil
}

// withExecMCPServers returns cfg plus the per-run servers. A per-run name that
// already exists in the resolved config (user, project or a built-in default)
// is refused: merging would let the new entry inherit that server's headers,
// env or OAuth while pointing at a different target.
func withExecMCPServers(cfg config.MCPConfig, run map[string]config.MCPServerConfig) (config.MCPConfig, error) {
	if len(run) == 0 {
		return cfg, nil
	}
	merged := make(map[string]config.MCPServerConfig, len(cfg.Servers)+len(run))
	for name, server := range cfg.Servers {
		merged[name] = server
	}
	for _, name := range sortedMCPServerNames(run) {
		if _, exists := merged[name]; exists {
			return config.MCPConfig{}, fmt.Errorf("o servidor MCP %q desta execução já existe na configuração; use outro nome", name)
		}
		merged[name] = run[name]
	}
	cfg.Servers = merged
	return cfg, nil
}

func sortedMCPServerNames(servers map[string]config.MCPServerConfig) []string {
	names := make([]string, 0, len(servers))
	for name := range servers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func execGetenv(deps appDeps) func(string) string {
	if deps.getenv != nil {
		return deps.getenv
	}
	return os.Getenv
}
