package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func wireErrorProxyClient(t *testing.T, message string, data json.RawMessage, logs *bytes.Buffer, shared bool) *sdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	server := sdk.NewServer(&sdk.Implementation{Name: "downstream", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{Name: "failure", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return nil, &jsonrpc.Error{Code: -32603, Message: message, Data: data}
	})
	st, ct := sdk.NewInMemoryTransports()
	downstreamServer, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = downstreamServer.Close() })
	downstream, err := sdk.NewClient(&sdk.Implementation{Name: "proxy", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = downstream.Close() })
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	ps := &proxySession{downstream: downstream, logger: logger, serverName: "fixture"}
	if shared {
		ps.sharedTools = newSharedToolCoordinator(logger, []string{"failure"}, 0, 0)
	}
	upstream := sdk.NewServer(&sdk.Implementation{Name: "upstream", Version: "1"}, nil)
	upstream.AddTool(&sdk.Tool{Name: "failure", InputSchema: map[string]any{"type": "object"}}, makeProxyToolHandler(ps, "failure"))
	st, ct = sdk.NewInMemoryTransports()
	upstreamServer, err := upstream.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upstreamServer.Close() })
	client, err := sdk.NewClient(&sdk.Implementation{Name: "caller", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestProxyForwardsDownstreamWireError(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct", true: "shared"}[shared], func(t *testing.T) {
			var logs bytes.Buffer
			client := wireErrorProxyClient(t, "downstream failure", json.RawMessage(`{"reason":"broken"}`), &logs, shared)
			_, err := client.CallTool(context.Background(), &sdk.CallToolParams{Name: "failure"})
			var wire *jsonrpc.Error
			if !errors.As(err, &wire) {
				t.Fatalf("got %v, want JSON-RPC error", err)
			}
			if wire.Code != -32603 || wire.Message != "downstream failure" || string(wire.Data) != `{"reason":"broken"}` {
				t.Fatalf("got code %d message %q data %s", wire.Code, wire.Message, wire.Data)
			}
		})
	}
}

func TestProxyLogsTruncatedDownstreamWireError(t *testing.T) {
	var logs bytes.Buffer
	data := json.RawMessage(`"` + strings.Repeat("x", 3000) + `"`)
	client := wireErrorProxyClient(t, "downstream failure", data, &logs, false)
	_, _ = client.CallTool(context.Background(), &sdk.CallToolParams{Name: "failure"})
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["code"] != float64(-32603) || entry["data"] != string(data[:2048]) {
		t.Fatalf("unexpected error attributes: code=%v data=%v", entry["code"], entry["data"])
	}
}

func TestProxyTruncatesDownstreamWireErrorDataAtRuneBoundary(t *testing.T) {
	var logs bytes.Buffer
	// The three-byte rune starting at offset 2047 straddles the 2048-byte cap.
	data := json.RawMessage(`"` + strings.Repeat("x", 2046) + strings.Repeat("€", 400) + `"`)
	client := wireErrorProxyClient(t, "downstream failure", data, &logs, false)
	_, _ = client.CallTool(context.Background(), &sdk.CallToolParams{Name: "failure"})
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["data"] != string(data[:2047]) {
		t.Fatalf("got data suffix %q, want cut before the straddling rune", entry["data"].(string)[2040:])
	}
}

func TestProxyClassifiesWireErrorBeforeForwarding(t *testing.T) {
	var logs bytes.Buffer
	client := wireErrorProxyClient(t, "client is closing", json.RawMessage(`{"reason":"closed"}`), &logs, false)
	result, err := client.CallTool(context.Background(), &sdk.CallToolParams{Name: "failure"})
	if err != nil {
		t.Fatalf("got protocol error %v, want availability tool result", err)
	}
	if result == nil || !result.IsError || len(result.Content) == 0 {
		t.Fatalf("got result %#v, want availability tool result", result)
	}
	text, ok := result.Content[0].(*sdk.TextContent)
	if !ok || !strings.Contains(text.Text, "config_drift") {
		t.Fatalf("got availability content %#v, want config_drift", result.Content)
	}
	lines := bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n"))
	var entry map[string]any
	if err := json.Unmarshal(lines[len(lines)-1], &entry); err != nil {
		t.Fatal(err)
	}
	if entry["code"] != float64(-32603) || entry["data"] != `{"reason":"closed"}` {
		t.Fatalf("unexpected error attributes: code=%v data=%v", entry["code"], entry["data"])
	}
}
