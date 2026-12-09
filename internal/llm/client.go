package llm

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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/sse"
)

type Client struct {
	model config.Model
	http  *http.Client
	idle  time.Duration
}

func NewClient(model config.Model, connect, idle time.Duration) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = idle
	return &Client{model: model, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, idle: idle}
}

type wireRequest struct {
	Request
	EnableThinking  *bool             `json:"enable_thinking,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	ResponseFormat  map[string]string `json:"response_format,omitempty"`
}

func effectiveThinking(model config.Model, req Request) string {
	thinking := model.Thinking
	if thinking != "" && req.Purpose == "intent" {
		return "off"
	}
	return thinking
}

func modelRequest(model config.Model, req Request, thinking string) wireRequest {
	req.Model, req.Stream = model.Name, true
	req.StreamOptions = map[string]bool{"include_usage": true}
	wire := wireRequest{Request: req}
	if thinking != "" {
		enabled := thinking != "off"
		wire.EnableThinking = &enabled
		if enabled && thinking != "on" {
			wire.ReasoningEffort = thinking
		}
		if !enabled && req.JSONOnly {
			wire.ResponseFormat = map[string]string{"type": "json_object"}
		}
	}
	return wire
}

type RequestSize struct {
	Bytes                int `json:"request_bytes"`
	EstimatedInputTokens int `json:"estimated_input_tokens"`
	OutputReserve        int `json:"output_reserve"`
	EstimatedTotalTokens int `json:"estimated_total_tokens"`
}

func (s RequestSize) SmallerThan(previous RequestSize) bool {
	return s.Bytes < previous.Bytes && s.EstimatedTotalTokens < previous.EstimatedTotalTokens
}

func EstimateRequest(model config.Model, req Request, reserve int) (RequestSize, error) {
	data, err := json.Marshal(modelRequest(model, req, effectiveThinking(model, req)))
	tokens := (len(data) + 2) / 3
	return RequestSize{len(data), tokens, reserve, tokens + reserve}, err
}

func (c *Client) Send(ctx context.Context, req Request) (out Response, err error) {
	thinking := effectiveThinking(c.model, req)
	defer func() { out.Thinking = thinking }()
	payload, err := json.Marshal(modelRequest(c.model, req, thinking))
	if err != nil {
		return Response{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	endpoint := strings.TrimRight(c.model.BaseURL, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint += "/chat/completions"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return Response{}, err
	}
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream")
	if c.model.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+c.model.APIKey)
	}
	reply, err := c.http.Do(request)
	if err != nil {
		return Response{}, err
	}
	defer reply.Body.Close()
	if reply.StatusCode < 200 || reply.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(reply.Body, 4096))
		failure := parseFailure(text, c.model.APIKey)
		httpErr := &HTTPError{Status: reply.StatusCode, Body: failure.Message, Code: failure.Code,
			RetryAfter: retryAfter(reply.Header.Get("Retry-After"))}
		if thinking != "" && (reply.StatusCode == 400 || reply.StatusCode == 422) {
			return Response{}, fmt.Errorf("provider rejected request with thinking mode %q: %w", thinking, httpErr)
		}
		return Response{}, httpErr
	}
	typ, _, _ := mime.ParseMediaType(reply.Header.Get("Content-Type"))
	if typ != "text/event-stream" {
		return Response{}, fmt.Errorf("model returned %q instead of a streamed response", typ)
	}
	var stream io.Reader = reply.Body
	if c.idle > 0 {
		t := time.AfterFunc(c.idle, cancel)
		defer t.Stop()
		stream = idleReader{Reader: reply.Body, timer: t, duration: c.idle}
	}
	return receive(ctx, sse.New(stream), c.model.APIKey)
}

type idleReader struct {
	io.Reader
	timer    *time.Timer
	duration time.Duration
}

func (r idleReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.duration)
	}
	return n, err
}

func retryAfter(value string) time.Duration {
	if n, err := strconv.ParseInt(value, 10, 32); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(value); err == nil {
		return time.Until(t)
	}
	return 0
}

type chunk struct {
	Choices []struct {
		Index  int    `json:"index"`
		Finish string `json:"finish_reason"`
		Delta  struct {
			Content string `json:"content"`
			Calls   []struct {
				Index int `json:"index"`
				Call
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		Prompt         int64  `json:"prompt_tokens"`
		Input          int64  `json:"input_tokens"`
		Completion     int64  `json:"completion_tokens"`
		Output         int64  `json:"output_tokens"`
		CacheRead      *int64 `json:"cache_read_tokens"`
		CacheReadInput *int64 `json:"cache_read_input_tokens"`
		PromptHit      *int64 `json:"prompt_cache_hit_tokens"`
		Details        struct {
			Cached *int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error   json.RawMessage `json:"error"`
	Code    json.RawMessage `json:"code"`
	Type    string          `json:"type"`
	Message string          `json:"message"`
}

func receive(ctx context.Context, stream *sse.Stream, key string) (Response, error) {
	var result Response
	var text strings.Builder
	calls := map[int]Call{}
	var terminal error
	for {
		frame, err := stream.NextFrame()
		if err != nil {
			if errors.Is(err, io.EOF) && result.Reason != "" {
				break
			}
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			terminal = err
			break
		}
		if frame.Data == "[DONE]" {
			break
		}
		var event chunk
		raw := []byte(frame.Data)
		if err = json.Unmarshal(raw, &event); err != nil {
			if frame.Event == "error" {
				failure := parseFailure(raw, key)
				terminal = &failure
			} else {
				terminal = fmt.Errorf("invalid model event: %w", err)
			}
			break
		}
		for _, choice := range event.Choices {
			if choice.Index != 0 {
				continue
			}
			text.WriteString(choice.Delta.Content)
			for _, part := range choice.Delta.Calls {
				current := calls[part.Index]
				current.ID = mergeCallLabel(current.ID, part.ID)
				if part.Type != "" {
					current.Type = part.Type
				}
				current.Function.Name = mergeCallLabel(current.Function.Name, part.Function.Name)
				current.Function.Arguments += part.Function.Arguments
				calls[part.Index] = current
			}
			if choice.Finish != "" {
				result.Reason = choice.Finish
			}
		}
		if u := event.Usage; u != nil {
			result.Usage = Usage{InputTokens: max(u.Prompt, u.Input), OutputTokens: max(u.Completion, u.Output), Reported: true}
			for _, n := range []*int64{u.Details.Cached, u.CacheRead, u.CacheReadInput, u.PromptHit} {
				if n != nil {
					result.Usage.CacheReadTokens = *n
					result.Usage.CacheReported = true
					break
				}
			}
		}
		explicitError := frame.Event == "error" || event.Type == "error" || (len(event.Error) != 0 && string(event.Error) != "null")
		if explicitError || (len(event.Choices) == 0 && len(event.Code) != 0 && event.Message != "") {
			failure := parseFailure(raw, key)
			if explicitError || IsInputOverflow(&failure) {
				terminal = &failure
				break
			}
		}
	}
	result.Text = text.String()
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if terminal != nil {
		return result, terminal
	}
	if result.Reason == "length" || result.Reason == "content_filter" {
		return result, fmt.Errorf("model stream ended: %s", result.Reason)
	}
	index := make([]int, 0, len(calls))
	for i := range calls {
		index = append(index, i)
	}
	sort.Ints(index)
	for _, i := range index {
		call := calls[i]
		if call.ID == "" || call.Function.Name == "" || !json.Valid([]byte(call.Function.Arguments)) {
			return result, errors.New("incomplete tool call in model stream")
		}
		if call.Type == "" {
			call.Type = "function"
		}
		result.Calls = append(result.Calls, call)
	}
	return result, nil
}

// IDs and names may arrive as fragments, repeated labels or cumulative values.
// Arguments remain byte fragments and are always concatenated.
func mergeCallLabel(current, part string) string {
	if strings.HasPrefix(current, part) {
		return current
	}
	if strings.HasPrefix(part, current) {
		return part
	}
	return current + part
}
