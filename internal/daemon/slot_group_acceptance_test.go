package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sharper-Flow/Vision-MCP-Manager/internal/config"
	"github.com/Sharper-Flow/Vision-MCP-Manager/internal/session"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const acceptanceEchoMCPServerJS = `
const readline = require('readline');
const rl = readline.createInterface({ input: process.stdin, terminal: false });
rl.on('line', (line) => {
  const msg = JSON.parse(line);
  if (msg.method === 'initialize') {
    process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: msg.id, result: { protocolVersion: '2025-03-26', capabilities: { tools: { listChanged: false } }, serverInfo: { name: 'echo-test', version: '1.0.0' } } }) + '\n');
  } else if (msg.method === 'notifications/initialized') {
  } else if (msg.method === 'tools/list') {
    process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: msg.id, result: { tools: [{ name: 'echo', description: 'Echoes input back', inputSchema: { type: 'object', properties: { message: { type: 'string' } } } }] } }) + '\n');
  } else if (msg.method === 'tools/call') {
    process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: msg.id, result: { content: [{ type: 'text', text: 'echo: ' + (msg.params?.arguments?.message || '') + ' pid=' + process.pid }] } }) + '\n');
  }
});
`

func skipIfNoNodeDaemon(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
}

func waitForTCP(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to accept connections", addr)
}

func reserveAcceptancePorts(t *testing.T, count int) (int, int, []net.Listener) {
	t.Helper()
	for base := config.MaxPort - count + 1; base >= config.MinPort; base-- {
		var held []net.Listener
		for port := base; port < base+count; port++ {
			listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
			if err != nil {
				break
			}
			held = append(held, listener)
		}
		if len(held) == count {
			for port := config.MaxPort; port >= config.MinPort; port-- {
				if port >= base && port < base+count {
					continue
				}
				listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
				if err == nil {
					held = append(held, listener)
					return base, port, held
				}
			}
		}
		for _, listener := range held {
			_ = listener.Close()
		}
	}
	t.Fatal("no free slot and group ports")
	return 0, 0, nil
}

func TestSlotGroupAcceptance_VirtualRoutingDirectPortAndVersion(t *testing.T) {
	skipIfNoNodeDaemon(t)
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, "config"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmpDir, "runtime"))
	configPath := filepath.Join(tmpDir, "servers.yaml")

	const slotCount = 2
	basePort, groupPort, held := reserveAcceptancePorts(t, slotCount)
	t.Cleanup(func() {
		for _, listener := range held {
			_ = listener.Close()
		}
	})
	managementListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve management port: %v", err)
	}
	managementPort := managementListener.Addr().(*net.TCPAddr).Port
	if err := managementListener.Close(); err != nil {
		t.Fatalf("release management port %d: %v", managementPort, err)
	}
	data := []byte(fmt.Sprintf("slot_groups:\n  playwright:\n    template: playwright-slot\n    base_port: %d\n    count: %d\n    group_port: %d\n    defaults:\n      command: node\n      args: ['-e', %q]\n      autostart: true\n      session_timeout: 30s\n      max_sessions: 10\n      shared_read_only_tools: ['echo']\n      shared_result_cache_ttl: 1s\n", basePort, slotCount, groupPort, acceptanceEchoMCPServerJS))
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatalf("WriteFile(config): %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, listener := range held {
		if err := listener.Close(); err != nil {
			t.Fatalf("release reserved port: %v", err)
		}
	}
	d, err := New(Config{ConfigPath: configPath, Logger: logger, ManagementPort: managementPort, OwnershipRoot: filepath.Join(tmpDir, "ownership")})
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start(): %v", err)
	}
	defer d.Stop(5 * time.Second)
	for _, port := range []int{managementPort, groupPort, basePort, basePort + 1} {
		waitForTCP(t, fmt.Sprintf("127.0.0.1:%d", port))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	transport := &mcp.StreamableClientTransport{Endpoint: fmt.Sprintf("http://127.0.0.1:%d/mcp", groupPort)}
	client1 := mcp.NewClient(&mcp.Implementation{Name: "client-1", Version: "1.0.0"}, nil)
	client2 := mcp.NewClient(&mcp.Implementation{Name: "client-2", Version: "1.0.0"}, nil)
	sess1, err := client1.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client1.Connect to group port %d: %v", groupPort, err)
	}
	defer sess1.Close()
	sess2, err := client2.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("client2.Connect to group port %d: %v", groupPort, err)
	}
	defer sess2.Close()

	listener1 := d.portManager.Get("playwright-slot-1")
	listener2 := d.portManager.Get("playwright-slot-2")
	if listener1 == nil || listener2 == nil {
		t.Fatalf("group port %d: slot listeners missing", groupPort)
	}
	mgr1 := listener1.SessionManager.(*session.Manager)
	mgr2 := listener2.SessionManager.(*session.Manager)
	if mgr1.SessionCount() != 1 || mgr2.SessionCount() != 1 {
		t.Fatalf("group port %d: expected virtual routing to distribute sessions, got slot1=%d slot2=%d", groupPort, mgr1.SessionCount(), mgr2.SessionCount())
	}

	results := make([]string, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		res, err := sess1.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"message": "shared"}})
		if err != nil {
			t.Errorf("sess1.CallTool failed: %v", err)
			return
		}
		results[0] = res.Content[0].(*mcp.TextContent).Text
	}()
	go func() {
		defer wg.Done()
		res, err := sess2.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"message": "shared"}})
		if err != nil {
			t.Errorf("sess2.CallTool failed: %v", err)
			return
		}
		results[1] = res.Content[0].(*mcp.TextContent).Text
	}()
	wg.Wait()
	if results[0] == "" || results[1] == "" {
		t.Fatalf("expected both shared-tool results, got %q and %q", results[0], results[1])
	}
	if results[0] != results[1] {
		t.Fatalf("expected group proxy to preserve shared_read_only_tools behavior, got %q and %q", results[0], results[1])
	}

	directClient := mcp.NewClient(&mcp.Implementation{Name: "direct-client", Version: "1.0.0"}, nil)
	beforeDirect := mgr1.SessionCount()
	directSess, err := directClient.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: fmt.Sprintf("http://127.0.0.1:%d/mcp", basePort)}, nil)
	if err != nil {
		t.Fatalf("direct Connect to port %d: %v", basePort, err)
	}
	defer directSess.Close()
	if got := mgr1.SessionCount(); got != beforeDirect+1 {
		t.Fatalf("direct port %d: expected slot-1 sessions to increase from %d to %d, got %d", basePort, beforeDirect, beforeDirect+1, got)
	}
	directResult, err := directSess.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"message": "hi"}})
	if err != nil {
		t.Fatalf("direct CallTool on port %d: %v", basePort, err)
	}
	if len(directResult.Content) == 0 {
		t.Fatalf("direct port %d: empty echo result", basePort)
	}
	text, ok := directResult.Content[0].(*mcp.TextContent)
	if !ok || !strings.HasPrefix(text.Text, "echo: hi") {
		t.Fatalf("direct port %d: unexpected echo result %#v", basePort, directResult.Content[0])
	}

	managementURL := fmt.Sprintf("http://127.0.0.1:%d", managementPort)
	slotsResp, err := http.Get(managementURL + "/v1/slots/playwright")
	if err != nil {
		t.Fatalf("management port %d GET slots: %v", managementPort, err)
	}
	defer slotsResp.Body.Close()
	var slots struct {
		GroupName string `json:"group_name"`
		SlotCount int    `json:"slot_count"`
		Slots     []struct {
			Name string `json:"name"`
			Port int    `json:"port"`
		} `json:"slots"`
	}
	if slotsResp.StatusCode != http.StatusOK {
		t.Fatalf("management port %d GET slots: status %s", managementPort, slotsResp.Status)
	}
	if err := json.NewDecoder(slotsResp.Body).Decode(&slots); err != nil {
		t.Fatalf("management port %d decode slots: %v", managementPort, err)
	}
	if slots.GroupName != "playwright" || slots.SlotCount != slotCount || len(slots.Slots) != slotCount || slots.Slots[0].Name != "playwright-slot-1" || slots.Slots[0].Port != basePort || slots.Slots[1].Name != "playwright-slot-2" || slots.Slots[1].Port != basePort+1 {
		t.Fatalf("management port %d: unexpected slot group: %+v", managementPort, slots)
	}
	resp, err := http.Get(managementURL + "/version")
	if err != nil {
		t.Fatalf("management port %d GET /version: %v", managementPort, err)
	}
	defer resp.Body.Close()
	var versionResp struct {
		API map[string]bool `json:"api"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&versionResp); err != nil {
		t.Fatalf("decode /version: %v", err)
	}
	if !versionResp.API["v1_slots"] || !versionResp.API["v1_slot_groups"] {
		t.Fatalf("missing slot capabilities: %#v", versionResp.API)
	}
}
