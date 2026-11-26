package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/internal/sshmux"
	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func agentFromRequest(r *http.Request) (id, envelope string) {
	id = r.Header.Get("X-Agent-ID")
	auth := r.Header.Get("Authorization")
	envelope = strings.TrimPrefix(auth, "Bearer ")
	return id, envelope
}

type ctxKey string

const agentIDKey ctxKey = "agent_id"

func contextAgentID(ctx context.Context) string {
	if v := ctx.Value(agentIDKey); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

type Tools struct {
	st  *store.Store
	mux *sshmux.Mux
}

func New(st *store.Store, mux *sshmux.Mux) *Tools { return &Tools{st: st, mux: mux} }

func (t *Tools) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, env := agentFromRequest(r)
		if id == "" || env == "" {
			http.Error(w, "missing X-Agent-ID or Authorization", http.StatusUnauthorized)
			return
		}
		if err := t.st.AuthAgent(id, env); err != nil {
			http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
		t.st.TouchAgentSeen(id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), agentIDKey, id)))
	})
}

func (t *Tools) Handler() http.Handler {
	srv := server.NewMCPServer("sms", "0.1.0")
	add := func(tool mcp.Tool, h server.ToolHandlerFunc) {
		srv.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if id := contextAgentID(ctx); id != "" {
				t.st.TouchAgentAction(id)
			}
			return h(ctx, req)
		})
	}

	tool := mcp.NewTool("sms_ssh_exec",
		mcp.WithDescription("Execute a command on the agent's persistent shell for the given server alias. State (cwd, env, umask) persists across calls. A command that calls exit terminates the shell; the next call reconnects with a fresh one."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server","command"],"properties":{"server":{"type":"string"},"command":{"type":"string"},"io_timeout":{"type":"number"},"runtime_timeout":{"type":"number"}}}`)),
	)
	add(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		cmd := req.GetString("command", "")
		if sv == "" || cmd == "" {
			return mcp.NewToolResultError("server and command are required"), nil
		}
		if err := t.st.CheckGrant(agentID, sv, false); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		ioTo := time.Duration(req.GetFloat("io_timeout", 10)) * time.Second
		rtTo := time.Duration(req.GetFloat("runtime_timeout", 0)) * time.Second
		res := t.mux.Exec(agentID, sv, cmd, ioTo, rtTo)
		t.st.Log(agentID, sv, cmd, res.Status, res.ExitCode)
		return mcp.NewToolResultStructured(res, toText(res)), nil
	})

	pollTool := mcp.NewTool("sms_ssh_poll",
		mcp.WithDescription("Poll a previously started command by handle_id."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["handle_id"],"properties":{"handle_id":{"type":"string"}}}`)),
	)
	add(pollTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		hid := req.GetString("handle_id", "")
		if hid == "" {
			return mcp.NewToolResultError("handle_id required"), nil
		}
		res, ok := t.mux.Poll(hid, agentID)
		if !ok {
			return mcp.NewToolResultError("unknown handle_id"), nil
		}
		return mcp.NewToolResultStructured(res, toText(res)), nil
	})

	intTool := mcp.NewTool("sms_ssh_interrupt",
		mcp.WithDescription("Send Ctrl+C to the running command on the given server."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server"],"properties":{"server":{"type":"string"}}}`)),
	)
	add(intTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		if err := t.st.CheckGrant(agentID, sv, false); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := t.mux.Interrupt(agentID, sv, ""); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText("interrupted"), nil
	})

	closeTool := mcp.NewTool("sms_ssh_close",
		mcp.WithDescription("Close this agent's persistent shell on the given server."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server"],"properties":{"server":{"type":"string"}}}`)),
	)
	add(closeTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		t.mux.CloseSession(agentID, sv)
		return mcp.NewToolResultText("closed"), nil
	})

	readTool := mcp.NewTool("sms_sftp_read",
		mcp.WithDescription("Read a remote file (max 2MB)."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server","path"],"properties":{"server":{"type":"string"},"path":{"type":"string"}}}`)),
	)
	add(readTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		path := req.GetString("path", "")
		if err := t.st.CheckGrant(agentID, sv, true); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, err := t.mux.SFTPRead(agentID, sv, path)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(string(b)), nil
	})

	writeTool := mcp.NewTool("sms_sftp_write",
		mcp.WithDescription("Write content to a remote file (max 2MB)."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server","path","content"],"properties":{"server":{"type":"string"},"path":{"type":"string"},"content":{"type":"string"},"append":{"type":"boolean"},"make_dirs":{"type":"boolean"}}}`)),
	)
	add(writeTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		path := req.GetString("path", "")
		content := req.GetString("content", "")
		if err := t.st.CheckGrant(agentID, sv, true); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		args := req.GetArguments()
		appendMode, _ := args["append"].(bool)
		makeDirs, _ := args["make_dirs"].(bool)
		if err := t.mux.SFTPWrite(agentID, sv, path, []byte(content), appendMode, makeDirs, 0); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText("written"), nil
	})

	h := server.NewStreamableHTTPServer(srv)
	return t.authMiddleware(h)
}

func toText(res sshmux.ExecResult) string {
	return fmt.Sprintf("status=%s exit=%d handle=%s\n%s", res.Status, res.ExitCode, res.HandleID, res.Output)
}
