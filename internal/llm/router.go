package llm

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/config"
)

type lane struct {
	client Sender
	slots  chan struct{}
}
type Router struct {
	fast, strong lane
	delay        time.Duration
}

func NewRouter(fast, strong Sender, fastSlots, strongSlots int) *Router {
	return &Router{lane{fast, make(chan struct{}, max(1, fastSlots))}, lane{strong, make(chan struct{}, max(1, strongSlots))}, 250 * time.Millisecond}
}

func ConfiguredRouter(conf config.Config) *Router {
	fast := NewClient(conf.Fast, conf.ConnectTimeout, conf.IdleTimeout)
	strong := NewClient(conf.Strong, conf.ConnectTimeout, conf.IdleTimeout)
	return NewRouter(fast, strong, conf.FastSlots, conf.StrongSlots)
}

func (l lane) send(ctx context.Context, req Request) (Response, error) {
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case l.slots <- struct{}{}:
	}
	defer func() { <-l.slots }()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	return l.client.Send(ctx, req)
}

func (r *Router) Complete(ctx context.Context, tier Tier, req Request) (Response, error) {
	selected := r.fast
	if tier == Strong {
		selected = r.strong
	}
	for attempts := 0; ; {
		result, err := selected.send(ctx, req)
		if err == nil {
			return result, nil
		}
		if result.Text != "" || len(result.Calls) > 0 || ctx.Err() != nil || IsInputOverflow(err) {
			return result, err
		}
		var httpErr *HTTPError
		if req.JSONOnly && errors.As(err, &httpErr) && unsupportedJSONMode(httpErr) {
			req.JSONOnly = false
			emit(req, "json_mode_fallback", map[string]any{"status": httpErr.Status})
			continue
		}
		if req.ToolChoice == "none" && errors.As(err, &httpErr) && unsupportedNone(httpErr) {
			req.Tools, req.ToolChoice = nil, ""
			emit(req, "tool_choice_none_fallback", map[string]any{"status": httpErr.Status})
			continue
		}
		if attempts == 2 || !retryable(err) {
			return result, err
		}
		delay := r.delay * (1 << attempts)
		if errors.As(err, &httpErr) && httpErr.RetryAfter > delay {
			delay = httpErr.RetryAfter
		}
		if limit, ok := ctx.Deadline(); ok && time.Until(limit) <= delay {
			return result, err
		}
		attempts++
		emit(req, "model_transport_retry", map[string]any{"attempt": attempts + 1, "delay_seconds": delay.Seconds()})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		case <-timer.C:
		}
	}
}

func emit(req Request, event string, data map[string]any) {
	if req.Event != nil {
		req.Event(event, data)
	}
}

func unsupportedNone(e *HTTPError) bool {
	body := strings.ToLower(e.Body)
	return (e.Status == 400 || e.Status == 422) &&
		strings.Contains(body, "tool_choice") &&
		(strings.Contains(body, "none") || strings.Contains(body, "unsupported"))
}

func unsupportedJSONMode(e *HTTPError) bool {
	body := strings.ToLower(e.Body)
	return (e.Status == 400 || e.Status == 422) && (strings.Contains(body, "response_format") || strings.Contains(body, "json mode"))
}
func retryable(err error) bool {
	var h *HTTPError
	if errors.As(err, &h) {
		return h.Status == 429 || h.Status == 408 || h.Status >= 500
	}
	var n net.Error
	return errors.As(err, &n) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}
