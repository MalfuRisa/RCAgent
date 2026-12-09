package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type HTTPError struct {
	Status     int
	Body       string
	Code       string
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("model HTTP %d: %s", e.Status, e.Body) }

type ProviderError struct {
	Code    string
	Message string
}

func (e *ProviderError) Error() string { return e.Message }

type failureFields struct {
	Code    json.RawMessage `json:"code"`
	Type    string          `json:"type"`
	Message string          `json:"message"`
}

func parseFailure(raw []byte, key string) ProviderError {
	message := strings.TrimSpace(string(raw))
	var body struct {
		failureFields
		Error json.RawMessage `json:"error"`
	}
	code := ""
	if json.Unmarshal(raw, &body) == nil {
		details := body.failureFields
		message = details.Message
		if len(body.Error) > 0 && string(body.Error) != "null" {
			var nested failureFields
			if json.Unmarshal(body.Error, &nested) == nil {
				if len(nested.Code) != 0 || nested.Type != "" {
					details = nested
				}
				if nested.Message != "" {
					message = nested.Message
				}
			} else {
				var text string
				if json.Unmarshal(body.Error, &text) == nil {
					message = text
				}
			}
		}
		if len(details.Code) != 0 && json.Unmarshal(details.Code, &code) != nil {
			code = string(details.Code)
		}
		if code == "" && overflowCode(details.Type) {
			code = details.Type
		}
	}
	if message == "" {
		message = "provider returned an error object"
	}
	if key != "" {
		message = strings.ReplaceAll(message, key, "[REDACTED]")
		code = strings.ReplaceAll(code, key, "[REDACTED]")
	}
	return ProviderError{Code: code, Message: message}
}

func overflowCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "context_length_exceeded", "input_context_length_exceeded", "context_window_exceeded",
		"max_context_length_exceeded", "prompt_too_long":
		return true
	default:
		return false
	}
}

var inputOverflowText = regexp.MustCompile(`(?i)\b(?:maximum context length is [0-9,]+ tokens|(?:input|prompt) (?:length|token count) exceed(?:s|ed)? (?:the )?(?:maximum |max )?(?:context (?:length|window)|[0-9,]+ tokens)|context (?:length|window) exceeded)\b`)

func IsInputOverflow(err error) bool {
	var code, message string
	var httpErr *HTTPError
	var providerErr *ProviderError
	switch {
	case errors.As(err, &httpErr):
		code, message = httpErr.Code, httpErr.Body
	case errors.As(err, &providerErr):
		code, message = providerErr.Code, providerErr.Message
	default:
		return false
	}
	if code != "" {
		return overflowCode(code)
	}
	return inputOverflowText.MatchString(message)
}
