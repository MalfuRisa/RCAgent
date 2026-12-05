// Package config loads the runtime configuration without initializing a model.
package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Model struct {
	Name, BaseURL, APIKey string
	Thinking              string
}

type Endpoint struct {
	URL, Token, Backend string
}

type Config struct {
	Workspace, Profile, Principal                  string
	Namespaces                                     []string
	Fast, Strong                                   Model
	Native, Business                               Endpoint
	FastSlots, StrongSlots, WorkerSlots, ToolSlots int
	ContextTokens, OutputReserve, ReadChars        int
	ConnectTimeout, IdleTimeout, MCPTimeout        time.Duration
	TraceRequests                                  bool
}

func Load() (Config, error) {
	return From(os.Getenv)
}

func From(env func(string) string) (Config, error) {
	c := Config{
		Profile:       setting(env, "RCAGENT_MCP_PROFILE", "native"),
		Principal:     env("RCAGENT_WORKSPACE_PRINCIPAL"),
		Native:        Endpoint{strings.TrimSpace(env("RCAGENT_NATIVE_MCP_URL")), env("RCAGENT_NATIVE_MCP_TOKEN"), env("RCAGENT_V5_QUERIES_HTTP_URL")},
		Business:      Endpoint{strings.TrimSpace(env("RCAGENT_BUSINESS_MCP_URL")), env("RCAGENT_BUSINESS_MCP_TOKEN"), env("RCAGENT_BUSINESS_BACKEND_URL")},
		TraceRequests: strings.EqualFold(env("RCAGENT_NATIVE_TRACE_REQUESTS"), "true"),
	}
	switch c.Profile {
	case "native", "business", "integrated":
	default:
		return c, fmt.Errorf("RCAGENT_MCP_PROFILE must be native, business or integrated")
	}
	for _, name := range strings.Split(setting(env, "RCAGENT_ALLOWED_NAMESPACES", "*"), ",") {
		if value := strings.TrimSpace(name); value != "" {
			c.Namespaces = append(c.Namespaces, value)
		}
	}
	if len(c.Namespaces) == 0 {
		return c, fmt.Errorf("RCAGENT_ALLOWED_NAMESPACES must not be empty")
	}
	c.Workspace = env("RCAGENT_WORKSPACE_ROOT")
	if c.Workspace == "" {
		root, err := filepath.Abs("var/incident-workspaces")
		if err != nil {
			return c, err
		}
		c.Workspace = root
	}
	if !filepath.IsAbs(c.Workspace) {
		return c, fmt.Errorf("RCAGENT_WORKSPACE_ROOT must be absolute")
	}
	base := Model{
		Name:     setting(env, "RCAGENT_LLM_MODEL", "gpt-5-mini"),
		BaseURL:  setting(env, "RCAGENT_LLM_BASE_URL", "https://api.openai.com/v1"),
		APIKey:   setting(env, "RCAGENT_LLM_API_KEY", env("OPENAI_API_KEY")),
		Thinking: strings.ToLower(strings.TrimSpace(env("RCAGENT_LLM_THINKING"))),
	}
	c.Fast, c.Strong = model(env, "FAST", base), model(env, "STRONG", base)
	for _, mode := range []string{base.Thinking, c.Fast.Thinking, c.Strong.Thinking} {
		switch mode {
		case "", "off", "low", "medium", "high", "on":
		default:
			return c, fmt.Errorf("model thinking must be off, low, medium, high, on, or empty")
		}
	}
	for _, value := range []string{c.Fast.BaseURL, c.Strong.BaseURL, c.Business.URL, c.Native.URL} {
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
			return c, fmt.Errorf("invalid model or MCP HTTP endpoint")
		}
	}
	for _, item := range []struct {
		name          string
		value         *int
		fallback, min int
	}{
		{"FAST_MODEL_CONCURRENCY", &c.FastSlots, 4, 1}, {"STRONG_MODEL_CONCURRENCY", &c.StrongSlots, 1, 1},
		{"NATIVE_WORKER_CONCURRENCY", &c.WorkerSlots, 5, 1}, {"NATIVE_CONCURRENCY", &c.ToolSlots, 8, 1},
		{"MODEL_CONTEXT_TOKENS", &c.ContextTokens, 0, 0}, {"MODEL_OUTPUT_RESERVE_TOKENS", &c.OutputReserve, 0, 0},
		{"PLANNER_READ_BUDGET_CHARS", &c.ReadChars, 8000, 1},
	} {
		value, err := integer(env, item.name, item.fallback, item.min)
		if err != nil {
			return c, err
		}
		*item.value = value
	}
	if c.ContextTokens == 0 {
		chars, err := integer(env, "CONTEXT_MAX_CHARS", 96000, 3)
		if err != nil {
			return c, err
		}
		c.ContextTokens = chars / 3
	}
	for _, item := range []struct {
		name     string
		value    *time.Duration
		fallback int
	}{
		{"INVESTIGATION_CONNECT_TIMEOUT", &c.ConnectTimeout, 30},
		{"INVESTIGATION_IDLE_TIMEOUT", &c.IdleTimeout, 300}, {"NATIVE_MCP_TIMEOUT", &c.MCPTimeout, 300},
	} {
		number, err := strconv.ParseFloat(setting(env, "RCAGENT_"+item.name, strconv.Itoa(item.fallback)), 64)
		if err != nil || !(number > 0 && number < float64(math.MaxInt64)/float64(time.Second)) {
			return c, fmt.Errorf("RCAGENT_%s must be a positive timeout in seconds", item.name)
		}
		*item.value = time.Duration(number * float64(time.Second))
	}
	return c, nil
}

func setting(env func(string) string, name, fallback string) string {
	if v := strings.TrimSpace(env(name)); v != "" {
		return v
	}
	return fallback
}

func integer(env func(string) string, name string, fallback, min int) (int, error) {
	key := "RCAGENT_" + name
	n, err := strconv.Atoi(setting(env, key, strconv.Itoa(fallback)))
	if err != nil || n < min {
		return 0, fmt.Errorf("%s must be an integer >= %d", key, min)
	}
	return n, nil
}

func model(env func(string) string, role string, base Model) Model {
	prefix := "RCAGENT_LLM_" + role + "_"
	return Model{
		Name:     setting(env, prefix+"MODEL", base.Name),
		BaseURL:  setting(env, prefix+"BASE_URL", base.BaseURL),
		APIKey:   setting(env, prefix+"API_KEY", base.APIKey),
		Thinking: strings.ToLower(setting(env, prefix+"THINKING", base.Thinking)),
	}
}

func (c Config) Secrets() []string {
	return []string{c.Fast.APIKey, c.Strong.APIKey, c.Native.Token, c.Business.Token}
}
