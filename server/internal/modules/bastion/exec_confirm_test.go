package bastion

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/ai"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/mcp"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// bastion_exec 会在主机上执行命令，AI 对话与外部 MCP 调用都必须先回到平台确认。
func TestBastionExecToolRequiresConfirmation(t *testing.T) {
	reg := ai.NewToolRegistry()
	(&Module{}).registerAITools(reg)
	tool, ok := reg.Get("bastion_exec")
	if !ok {
		t.Fatal("bastion_exec not registered")
	}
	if !tool.RequiresConfirmation {
		t.Fatal("bastion_exec must require confirmation")
	}
	if tool.Permission != PermConnect {
		t.Fatalf("permission %q", tool.Permission)
	}
}

func TestBastionExecMCPCallPendsConfirmation(t *testing.T) {
	reg := ai.NewToolRegistry()
	(&Module{}).registerAITools(reg)
	var pendingTool string
	var pendingArgs json.RawMessage
	srv := mcp.NewWithOptions(reg, func(ctx context.Context, tok, ip string) (*rbac.Principal, error) {
		if tok != "fake-api-token" {
			return nil, errors.New("bad token")
		}
		return &rbac.Principal{UserID: 9, Username: "ops", TokenID: 3, AuthMethod: "token", Permissions: []string{PermConnect}}, nil
	}, mcp.Options{
		Pending: func(ctx context.Context, p *rbac.Principal, tool string, args json.RawMessage) (string, error) {
			pendingTool, pendingArgs = tool, args
			return "/api/v1/ai/tool-calls/pc-x/confirm", nil
		},
		Audit: func(context.Context, mcp.AuditRecord) {},
	})

	post := func(body string) map[string]any {
		req := httptest.NewRequest(http.MethodPost, "http://matrix.example.com/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fake-api-token")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v %s", err, w.Body.String())
		}
		return out
	}

	// tools/list 标记为破坏性操作。
	list := post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	b, _ := json.Marshal(list["result"])
	var lr struct {
		Tools []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Annotations struct {
				ReadOnlyHint    bool `json:"readOnlyHint"`
				DestructiveHint bool `json:"destructiveHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(b, &lr)
	if len(lr.Tools) != 1 || lr.Tools[0].Name != "bastion_exec" || lr.Tools[0].Annotations.ReadOnlyHint || !lr.Tools[0].Annotations.DestructiveHint {
		t.Fatalf("tools/list %s", b)
	}

	// tools/call 只生成待确认记录，不执行（Module 没有依赖，若真的执行会报错而不是返回 pending）。
	call := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bastion_exec","arguments":{"asset_id":1,"command":"uptime"}}}`)
	b, _ = json.Marshal(call["result"])
	var cr struct {
		IsError           bool           `json:"isError"`
		StructuredContent map[string]any `json:"structuredContent"`
	}
	_ = json.Unmarshal(b, &cr)
	if cr.IsError || cr.StructuredContent["status"] != "pending_confirmation" || cr.StructuredContent["confirm_path"] != "/api/v1/ai/tool-calls/pc-x/confirm" {
		t.Fatalf("tools/call %s", b)
	}
	if pendingTool != "bastion_exec" || !strings.Contains(string(pendingArgs), "uptime") {
		t.Fatalf("pending %q %s", pendingTool, pendingArgs)
	}
}
