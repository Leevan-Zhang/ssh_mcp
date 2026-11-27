package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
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
	srv := server.NewMCPServer("sms", "0.2.0", server.WithInstructions(smsInstructions))
	add := func(tool mcp.Tool, h server.ToolHandlerFunc) {
		srv.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if id := contextAgentID(ctx); id != "" {
				t.st.TouchAgentAction(id)
			}
			return h(ctx, req)
		})
	}

	tool := mcp.NewTool("sms_ssh_exec",
		mcp.WithDescription("Execute a command on the agent's persistent shell for the given server alias. One foreground command per server: refused with 'session busy' while a job is live. State (cwd, env, umask) persists across calls within one shell; a rebuilt shell is declared with new_session=1. Blocks up to 50s (io_timeout is idle time since last byte, default 10s); then returns running/no_output with a pollable handle. Commands MUST be non-interactive. Output keeps the head (32768 runes) and reports truncated=true when cut."),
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
		mcp.WithDescription("Check a previously started command by handle_id. wait_seconds (0-50, default 0) blocks until the job reaches a terminal status or the wait elapses; done=false means still running. Terminal: success/command_failed/error. Interim: running/no_output/runtime_timeout."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["handle_id"],"properties":{"handle_id":{"type":"string"},"wait_seconds":{"type":"number"}}}`)),
	)
	add(pollTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		hid := req.GetString("handle_id", "")
		if hid == "" {
			return mcp.NewToolResultError("handle_id required"), nil
		}
		wait := req.GetFloat("wait_seconds", 0)
		if wait < 0 {
			wait = 0
		}
		if wait > 50 {
			wait = 50
		}
		if wait > 0 {
			res, ok, _ := t.mux.PollWait(hid, agentID, time.Duration(wait*float64(time.Second)))
			if !ok {
				return mcp.NewToolResultError("unknown handle_id (expired or never issued)"), nil
			}
			return mcp.NewToolResultStructured(res, toText(res)), nil
		}
		res, ok := t.mux.Poll(hid, agentID)
		if !ok {
			return mcp.NewToolResultError("unknown handle_id (expired or never issued)"), nil
		}
		return mcp.NewToolResultStructured(res, toText(res)), nil
	})

	listTool := mcp.NewTool("sms_list_servers",
		mcp.WithDescription("List the servers this agent may address, with effective exec/sftp permissions. Use it to discover valid aliases before calling sms_ssh_exec; an alias absent here is unknown to you."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","properties":{}}`)),
	)
	add(listTool, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		vs, err := t.st.VisibleServers(agentID)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if vs == nil {
			vs = []store.VisibleServer{}
		}
		return mcp.NewToolResultStructured(vs, fmt.Sprintf("%d server(s) available", len(vs))), nil
	})

	intTool := mcp.NewTool("sms_ssh_interrupt",
		mcp.WithDescription("Send Ctrl+C to the running command on the given server. Optional handle_id pins the interrupt to one job; without it, interrupts the live job on that server."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server"],"properties":{"server":{"type":"string"},"handle_id":{"type":"string"}}}`)),
	)
	add(intTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		if sv == "" {
			return mcp.NewToolResultError("server is required"), nil
		}
		hid := req.GetString("handle_id", "")
		if err := t.st.CheckGrant(agentID, sv, false); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if err := t.mux.Interrupt(agentID, sv, hid); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText("interrupted"), nil
	})

	closeTool := mcp.NewTool("sms_ssh_close",
		mcp.WithDescription("Close this agent's persistent shell on the given server. Kills any running job on that server; answers 'no such session' when nothing is open."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server"],"properties":{"server":{"type":"string"}}}`)),
	)
	add(closeTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		if sv == "" {
			return mcp.NewToolResultError("server is required"), nil
		}
		if err := t.st.CheckGrant(agentID, sv, false); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !t.mux.HasSession(agentID, sv) {
			return mcp.NewToolResultText("no such session"), nil
		}
		t.mux.CloseSession(agentID, sv)
		return mcp.NewToolResultText("closed"), nil
	})

	readTool := mcp.NewTool("sms_sftp_read",
		mcp.WithDescription("Read a remote file as text, up to 2MB per call. Use offset (bytes) and limit (bytes, 0 = 2MB) to read slices of large files. Binary content is returned raw and may be mangled by the transport."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server","path"],"properties":{"server":{"type":"string"},"path":{"type":"string"},"offset":{"type":"number"},"limit":{"type":"number"}}}`)),
	)
	add(readTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		path := req.GetString("path", "")
		if sv == "" || path == "" {
			return mcp.NewToolResultError("server and path are required"), nil
		}
		offset := int64(req.GetFloat("offset", 0))
		limit := int64(req.GetFloat("limit", 0))
		if err := t.st.CheckGrant(agentID, sv, true); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, err := t.mux.SFTPRead(agentID, sv, path, offset, limit)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(string(b)), nil
	})

	writeTool := mcp.NewTool("sms_sftp_write",
		mcp.WithDescription("Write content to a remote file. content is capped at 2MB per call; larger files must be appended in chunks with append=true. make_dirs creates parent directories."),
		mcp.WithRawInputSchema(json.RawMessage(`{"type":"object","required":["server","path","content"],"properties":{"server":{"type":"string"},"path":{"type":"string"},"content":{"type":"string"},"append":{"type":"boolean"},"make_dirs":{"type":"boolean"}}}`)),
	)
	add(writeTool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		agentID := contextAgentID(ctx)
		sv := req.GetString("server", "")
		path := req.GetString("path", "")
		if path == "" {
			return mcp.NewToolResultError("server and path are required"), nil
		}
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
	exit := "?"
	if res.Status == sshmux.StatusSuccess || res.Status == sshmux.StatusCommandFailed {
		exit = strconv.Itoa(res.ExitCode)
	}
	head := fmt.Sprintf("status=%s exit=%s handle=%s truncated=%v new_session=%v session=%s\n", res.Status, exit, res.HandleID, res.Truncated, res.NewSession, res.SessionID)
	return head + res.Output
}
