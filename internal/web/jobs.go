package web

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

func (s *Server) submit(w http.ResponseWriter, r *http.Request, payload contract.Object) {
	question := strings.TrimSpace(contract.String(payload["question"]))
	if question == "" {
		fail(w, 400, "请输入调查问题。")
		return
	}
	if value := payload["incident_id"]; value != nil && !memory.ValidIncident(contract.String(value)) {
		fail(w, 400, "调查编号无效。")
		return
	}
	input := contract.Input{"incident_text": question}
	for _, name := range []string{"incident_id", "message_id", "target_cluster", "target_namespace", "target_resource", "query_window", "review_mode", "deadline"} {
		if v, ok := payload[name]; ok && v != nil {
			input[name] = v
		}
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		fail(w, 503, "RCAgent 正在停止。")
		return
	}
	ad, err := s.service.Admit(r.Context(), input)
	if err != nil {
		s.mu.Unlock()
		switch {
		case errors.Is(err, memory.ErrConflict):
			fail(w, 409, err.Error())
		case errors.Is(err, memory.ErrUnavailable):
			fail(w, 404, err.Error())
		default:
			fail(w, 400, "请求的调查参数无效。")
		}
		return
	}
	if !ad.New {
		s.mu.Unlock()
		// Admit also returns the current lease holder for a different message.
		if ad.MessageID != contract.String(input["message_id"]) {
			fail(w, 409, "这项调查已有一轮正在执行。")
			return
		}
		view := s.jobView(ad.RunID)
		if view == nil {
			view = turnView(ad.Turn)
		}
		jsonResponse(w, http.StatusAccepted, view)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{runID: ad.RunID, incident: ad.IncidentID, question: question, cancel: cancel, progress: []string{"已受理，正在核对调查范围。"}}
	s.jobs[j.runID] = j
	s.order = append(s.order, j.runID)
	reply := j.view()
	s.wg.Add(1)
	s.mu.Unlock()
	go s.run(ctx, j, ad, input)
	jsonResponse(w, 202, reply)
}
func (s *Server) run(ctx context.Context, j *job, ad memory.Admission, input contract.Input) {
	defer s.wg.Done()
	defer j.cancel()
	d, err := s.service.Execute(ctx, ad, input, "", func(event archive.Event) {
		hint := progressFor(event)
		if hint == "" {
			return
		}
		s.mu.Lock()
		j.progress = append(j.progress, hint)
		if len(j.progress) > 32 {
			j.progress = j.progress[len(j.progress)-32:]
		}
		s.mu.Unlock()
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	j.result = publicTurn(j.question, d.Report)
	if err != nil {
		j.result = contract.Object{"run_id": j.runID, "incident_id": j.incident, "question": j.question,
			"answer_status": "none", "status": "execution_error", "sources": []any{}, "body": "调查执行异常。请检查本轮运行归档后重试。"}
	}
	if len(s.order) > 64 {
		kept := []string{}
		for i, id := range s.order {
			if i < len(s.order)-64 && s.jobs[id].result != nil {
				delete(s.jobs, id)
			} else {
				kept = append(kept, id)
			}
		}
		s.order = kept
	}
}
func progressFor(event archive.Event) string {
	switch event.Type {
	case "intent_resolved":
		return "已解析本轮调查问题。"
	case "mcp_call_started":
		return "正在读取监控数据。"
	case "tool_result":
		if event.Payload["status"] == "ok" {
			return "已归档一份监控原始回执。"
		}
	case "historical_query_hit":
		return "已从历史归档中核对原始监控数据。"
	case "verified_finding":
		return event.Text
	case "evidence_phase_expired":
		return "取证窗口已到，正在整理可核实结果。"
	}
	return ""
}
func (j *job) view() contract.Object {
	if j.result != nil {
		return finished(maps.Clone(j.result), j.progress)
	}
	status := "running"
	if j.stopping {
		status = "stopping"
	}
	return contract.Object{"run_id": j.runID, "incident_id": j.incident, "question": j.question, "status": status,
		"finished": false, "sources": []any{}, "progress": slices.Clone(j.progress)}
}
func finished(value contract.Object, progress []string) contract.Object {
	if progress == nil {
		progress = []string{}
	}
	value["finished"], value["progress"] = true, slices.Clone(progress)
	return value
}
func (s *Server) poll(w http.ResponseWriter, r *http.Request, id string) {
	if v := s.jobView(id); v != nil {
		jsonResponse(w, 200, v)
		return
	}
	turn, err := s.service.Memory.GetRun(r.Context(), s.service.Owner, id)
	if memory.IsMissing(err) {
		fail(w, 404, "未找到当前配置下的运行。")
		return
	}
	if err != nil {
		fail(w, 500, "暂时无法读取运行。")
		return
	}
	jsonResponse(w, 200, turnView(turn))
}
func (s *Server) jobView(id string) contract.Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[id]; j != nil {
		return j.view()
	}
	return nil
}
func (s *Server) cancel(w http.ResponseWriter, id string) {
	s.mu.Lock()
	j := s.jobs[id]
	if j == nil || j.result != nil {
		s.mu.Unlock()
		fail(w, 409, "该运行已结束。")
		return
	}
	j.stopping = true
	j.cancel()
	value := j.view()
	s.mu.Unlock()
	jsonResponse(w, 200, value)
}
func publicTurn(question string, report engine.Report) contract.Object {
	cards := []contract.Object{}
	for _, source := range visibleSources(report) {
		cards = append(cards, sourceCard(source))
	}
	status, answer := report.ExecutionStatus, report.AnswerStatus
	if status == "cancelled" {
		status = "interrupted"
	}
	if report.AnswerSource == "program_clarification" {
		answer = "clarification"
	}
	limits := report.Limitations
	if limits == nil {
		limits = []string{}
	}
	return contract.Object{"run_id": report.RunID, "incident_id": report.IncidentID, "question": question, "status": status,
		"answer_status": answer, "body": report.Body, "limits": limits, "elapsed": report.Elapsed, "business_calls": report.Counts.BusinessCalls,
		"evidence_cards": report.VerifiedEvidenceCards, "narrative_body": report.NarrativeBody, "sources": cards}
}
