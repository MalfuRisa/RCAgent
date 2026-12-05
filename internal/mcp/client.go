// Package mcp connects read-only tools over MCP Streamable HTTP.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/sse"
)

type Family string

const (
	Native   Family = "native"
	Business Family = "business"
)

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}
type Transport interface {
	Open(context.Context) ([]Tool, error)
	Call(context.Context, string, contract.Object, func(queryID string)) (json.RawMessage, error)
	Close(context.Context) error
}
type Client struct {
	url, token        string
	http              *http.Client
	mu                sync.RWMutex
	protocol, session string
	serverInfo        contract.Object
	counter           atomic.Int64
	timeout           time.Duration
	cancellations     sync.WaitGroup
}
type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func NewClient(url, token string, connect, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext
	return &Client{url: url, token: token, timeout: timeout, http: &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *Client) Open(ctx context.Context) ([]Tool, error) {
	const selected = "2025-06-18"
	var init struct {
		Protocol   string          `json:"protocolVersion"`
		ServerInfo contract.Object `json:"serverInfo"`
	}
	headers, err := c.rpc(ctx, "initialize", contract.Object{
		"protocolVersion": selected, "capabilities": contract.Object{},
		"clientInfo": contract.Object{"name": "rcagent", "version": "1.0"},
	}, &init, nil)
	if err != nil {
		return nil, err
	}
	switch init.Protocol {
	case "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28":
	default:
		return nil, fmt.Errorf("unsupported MCP protocol version %q", init.Protocol)
	}
	c.mu.Lock()
	c.protocol, c.session = init.Protocol, headers.Get("Mcp-Session-Id")
	c.serverInfo = init.ServerInfo
	c.mu.Unlock()
	if init.Protocol != "2026-07-28" {
		if _, err = c.rpc(ctx, "notifications/initialized", nil, nil, nil); err != nil {
			return nil, err
		}
	}
	var tools []Tool
	seen := map[string]bool{}
	cursor := ""
	for {
		var page struct {
			Tools []Tool `json:"tools"`
			Next  string `json:"nextCursor"`
		}
		args := contract.Object{}
		if cursor != "" {
			args["cursor"] = cursor
		}
		if _, err = c.rpc(ctx, "tools/list", args, &page, nil); err != nil {
			return nil, err
		}
		tools = append(tools, page.Tools...)
		if page.Next == "" {
			return tools, nil
		}
		if seen[page.Next] {
			return nil, errors.New("MCP tools/list repeated a cursor")
		}
		seen[page.Next], cursor = true, page.Next
	}
}

func (c *Client) Identity() contract.Object {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return contract.Object{"serverInfo": c.serverInfo, "protocolVersion": c.protocol}
}

func (c *Client) Call(ctx context.Context, name string, args contract.Object, started func(string)) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var raw json.RawMessage
	_, err := c.rpc(ctx, "tools/call", contract.Object{"name": name, "arguments": args}, &raw, started)
	return raw, err
}
func (c *Client) Close(ctx context.Context) error {
	// The engine closes the session after generation. Give notices already
	// scheduled by tool calls their bounded chance to reach that session.
	c.cancellations.Wait()
	c.mu.RLock()
	active := c.session != ""
	c.mu.RUnlock()
	defer c.http.CloseIdleConnections()
	if !active {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.url, nil)
	if err != nil {
		return err
	}
	c.addHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != 405 && resp.StatusCode != 404 {
		return fmt.Errorf("MCP session close: HTTP %d", resp.StatusCode)
	}
	return nil
}
func (c *Client) addHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocol)
	}
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}
func (c *Client) rpc(ctx context.Context, method string, args contract.Object, out any, started func(string)) (http.Header, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	msg := contract.Object{"jsonrpc": "2.0", "method": method}
	var id int64
	if out != nil {
		id = c.counter.Add(1)
		msg["id"] = id
	}
	if args != nil {
		msg["params"] = args
	}
	req, err := c.post(ctx, msg)
	if err != nil {
		return nil, err
	}
	if method != "tools/call" {
		return c.readRPC(req, method, id, out)
	}
	return c.sendQuery(req, id, out, started)
}

func (c *Client) sendQuery(req *http.Request, id int64, out any, started func(string)) (http.Header, error) {
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, context.DeadlineExceeded
	}
	queryID := contract.ID("qry")
	req.Header.Set("X-Query-Id", queryID)
	req.Header.Set("X-Request-Timeout-Ms", strconv.FormatInt(max(1, remaining.Milliseconds()), 10))
	if started != nil {
		started(queryID)
	}
	// A cancelled request context also closes or resets the HTTP stream.
	header, err := c.readRPC(req, "tools/call", id, out)
	if cause := ctx.Err(); err != nil && cause != nil {
		c.sendCancellation(req.Header, id, cause)
		return header, cause
	}
	return header, err
}

func (c *Client) sendCancellation(original http.Header, id int64, cause error) {
	reason := "budget_investigation"
	if errors.Is(cause, context.Canceled) {
		reason = "user_cancelled"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	headers := original.Clone()
	headers.Del("X-Request-Timeout-Ms")
	if headers.Get("Mcp-Method") != "" {
		headers.Set("Mcp-Method", "notifications/cancelled")
		headers.Del("Mcp-Name")
	}
	c.cancellations.Add(1)
	go func() {
		defer c.cancellations.Done()
		defer cancel()
		msg := contract.Object{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": contract.Object{"requestId": id, "reason": reason}}
		req, err := c.post(ctx, msg)
		if err == nil {
			req.Header = headers
			_, _ = c.readRPC(req, "notifications/cancelled", 0, nil)
		}
	}()
}

func (c *Client) post(ctx context.Context, msg contract.Object) (*http.Request, error) {
	payload, err := contract.JSON(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	c.addHeaders(req)
	if req.Header.Get("MCP-Protocol-Version") == "2026-07-28" {
		req.Header.Set("Mcp-Method", contract.String(msg["method"]))
		if params, ok := msg["params"].(contract.Object); ok {
			if name := contract.String(params["name"]); name != "" {
				req.Header.Set("Mcp-Name", name)
			}
		}
	}
	return req, nil
}

func (c *Client) readRPC(req *http.Request, method string, id int64, out any) (http.Header, error) {
	reply, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer reply.Body.Close()
	if reply.StatusCode < 200 || reply.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(reply.Body, 2048))
		return nil, fmt.Errorf("MCP %s: HTTP %d: %s", method, reply.StatusCode, text)
	}
	if out == nil {
		return reply.Header, nil
	}
	typ, _, _ := mime.ParseMediaType(reply.Header.Get("Content-Type"))
	if typ == "text/event-stream" {
		stream := sse.New(reply.Body)
		for {
			value, err := stream.Next()
			if err != nil {
				return nil, fmt.Errorf("MCP %s did not complete: %w", method, err)
			}
			matched, err := rpcResult([]byte(value), id, out)
			if err != nil || matched {
				return reply.Header, err
			}
		}
	}
	body, err := io.ReadAll(io.LimitReader(reply.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	ok, err := rpcResult(body, id, out)
	if err == nil && !ok {
		err = errors.New("MCP response ID does not match request")
	}
	return reply.Header, err
}
func rpcResult(body []byte, id int64, out any) (bool, error) {
	var response rpcResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return false, err
	}
	var actual int64
	if len(response.ID) == 0 || json.Unmarshal(response.ID, &actual) != nil || actual != id {
		return false, nil
	}
	if response.Error != nil {
		return true, fmt.Errorf("JSON-RPC %d: %s", response.Error.Code, response.Error.Message)
	}
	return true, contract.Decode(response.Result, out)
}
