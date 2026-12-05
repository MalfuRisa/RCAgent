// Package web serves the embedded local RCAgent interface and polling API.
package web

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/MalfuRisa/RCAgent-Go/assets"
	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

const requestLimit = 128 << 10

type Server struct {
	service      *engine.Service
	origin, host string
	page         []byte
	mu           sync.Mutex
	jobs         map[string]*job
	order        []string
	closing      bool
	wg           sync.WaitGroup
}
type job struct {
	runID, incident, question string
	cancel                    context.CancelFunc
	progress                  []string
	result                    contract.Object
	stopping                  bool
}

func New(s *engine.Service, origin string) (*Server, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || origin != "http://"+u.Host {
		return nil, errors.New("web origin must be http://127.0.0.1:PORT")
	}
	page, err := assets.FS.ReadFile("RCAgent.html")
	if err != nil {
		return nil, err
	}
	return &Server{service: s, origin: origin, host: u.Host, page: page, jobs: map[string]*job{}}, nil
}
func (s *Server) Close() {
	s.mu.Lock()
	s.closing = true
	for _, j := range s.jobs {
		if j.result == nil {
			j.cancel()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'")
	if r.Host != s.host {
		fail(w, 403, "请通过本机启动地址访问 RCAgent。")
		return
	}
	if r.Method == "GET" && r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(s.page)
		return
	}
	var payload contract.Object
	if r.Method == "POST" {
		var status int
		var message string
		payload, status, message = s.post(w, r)
		if status != 0 {
			fail(w, status, message)
			return
		}
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/health":
		fast, strong := s.service.Config.Fast.Name, s.service.Config.Strong.Name
		jsonResponse(w, 200, contract.Object{"service": "rcagent-web", "ready": true, "model": fast, "fast_model": fast, "strong_model": strong})
	case r.Method == "GET" && r.URL.Path == "/api/incidents":
		s.list(w, r)
	case r.Method == "GET" && len(parts) == 3 && parts[0] == "api" && parts[1] == "incidents" && memory.ValidIncident(parts[2]):
		s.getIncident(w, r, parts[2])
	case r.Method == "POST" && r.URL.Path == "/api/runs":
		s.submit(w, r, payload)
	case len(parts) >= 3 && parts[0] == "api" && parts[1] == "runs" && memory.ValidRun(parts[2]):
		s.runRoute(w, r, parts)
	default:
		fail(w, 404, "请求的页面或记录不存在。")
	}
}
func (s *Server) post(w http.ResponseWriter, r *http.Request) (contract.Object, int, string) {
	if r.Header.Get("Origin") != s.origin {
		return nil, 403, "请从 RCAgent 本地页面提交请求。"
	}
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		return nil, 415, "请求正文必须是 JSON。"
	}
	if r.ContentLength == 0 || r.ContentLength > requestLimit {
		return nil, 413, "请求正文为空或过大。"
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, requestLimit))
	var limit *http.MaxBytesError
	if errors.As(err, &limit) || len(raw) == 0 {
		return nil, 413, "请求正文为空或过大。"
	}
	var data contract.Object
	if err != nil || contract.Decode(raw, &data) != nil || data == nil {
		return nil, 400, "无法读取请求正文。"
	}
	return data, 0, ""
}
func (s *Server) runRoute(w http.ResponseWriter, r *http.Request, parts []string) {
	key := parts[2]
	switch {
	case r.Method == "GET" && len(parts) == 3:
		s.poll(w, r, key)
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "cancel":
		s.cancel(w, key)
	case r.Method == "GET" && len(parts) == 5 && parts[3] == "sources" && archive.ValidSourceID(parts[4]):
		s.preview(w, r, key, parts[4])
	default:
		fail(w, 404, "请求的页面或记录不存在。")
	}
}
func jsonResponse(w http.ResponseWriter, status int, value any) {
	data, err := contract.JSON(value)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
func fail(w http.ResponseWriter, status int, text string) {
	jsonResponse(w, status, contract.Object{"error": text})
}
