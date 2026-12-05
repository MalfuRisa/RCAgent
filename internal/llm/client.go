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

type HTTPError struct {
	Status     int
	Body       string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("model HTTP %d: %s", e.Status, e.Body) }

type wireRequest struct {
	Request
	EnableThinking  *bool             `json:"enable_thinking,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	ResponseFormat  map[string]string `json:"response_format,omitempty"`
}

func (c *Client) Send(ctx context.Context, req Request) (out Response, err error) {
	thinking := c.model.Thinking
	if thinking != "" && req.Purpose == "intent" {
		thinking = "off"
	}
	defer func() { out.Thinking = thinking }()
	req.Model, req.Stream = c.model.Name, true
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
	payload, err := json.Marshal(wire)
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
		message := modelErrorMessage(text, c.model.APIKey)
		httpErr := &HTTPError{reply.StatusCode, message, retryAfter(reply.Header.Get("Retry-After"))}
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
	return receive(ctx, sse.New(stream))
}

func modelErrorMessage(body []byte, key string) string {
	message := strings.TrimSpace(string(body))
	var decoded struct {
		Error   struct{ Message string } `json:"error"`
		Message string                   `json:"message"`
	}
	if json.Unmarshal(body, &decoded) == nil {
		message = decoded.Error.Message
		if message == "" {
			message = decoded.Message
		}
		if message == "" {
			message = "provider returned an error object"
		}
	}
	if key != "" {
		message = strings.ReplaceAll(message, key, "[REDACTED]")
	}
	return message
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
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func receive(ctx context.Context, stream *sse.Stream) (Response, error) {
	var result Response
	var text strings.Builder
	calls := map[int]Call{}
	var terminal error
	for {
		line, err := stream.Next()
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
		if line == "[DONE]" {
			break
		}
		var event chunk
		if err = json.Unmarshal([]byte(line), &event); err != nil {
			terminal = fmt.Errorf("invalid model event: %w", err)
			break
		}
		if event.Error != nil {
			terminal = errors.New(event.Error.Message)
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
