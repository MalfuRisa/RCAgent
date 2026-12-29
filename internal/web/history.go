package web

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

const previewLimit = 64 << 10

func title(question string) string {
	word := []rune(strings.Join(strings.Fields(question), " "))
	if len(word) > 38 {
		return string(word[:38]) + "…"
	}
	return string(word)
}
func question(turn memory.Turn) string {
	var input contract.Input
	_ = contract.Decode(turn.Input, &input)
	return input.Question()
}
func running(turn memory.Turn) bool {
	return turn.Status == "running" && turn.LeaseUntil > float64(time.Now().UnixNano())/1e9
}
func turnView(turn memory.Turn) contract.Object {
	if running(turn) {
		return (&job{runID: turn.RunID, incident: turn.IncidentID, question: question(turn),
			progress: []string{"调查正在执行，等待结果。"}}).view()
	}
	var result engine.Delivery
	if len(turn.Delivery) > 0 && contract.Decode(turn.Delivery, &result) == nil {
		if result.Report.RunID == "" {
			result.Report.RunID = turn.RunID
		}
		if result.Report.IncidentID == "" {
			result.Report.IncidentID = turn.IncidentID
		}
		return finished(publicTurn(question(turn), result.Report), nil)
	}
	return finished(contract.Object{"run_id": turn.RunID, "incident_id": turn.IncidentID, "question": question(turn), "status": "interrupted",
		"answer_status": "none", "body": "这次运行未完成，可以在同一调查中重新提交。", "sources": []any{}}, nil)
}
func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	rows, err := s.service.Memory.History(r.Context(), s.service.Owner, "")
	if err != nil {
		fail(w, 500, "暂时无法读取调查列表。")
		return
	}
	items := map[string]contract.Object{}
	last := []string{}
	seen := map[string]bool{}
	for _, turn := range rows {
		if !seen[turn.IncidentID] {
			items[turn.IncidentID] = contract.Object{"id": turn.IncidentID, "title": title(question(turn))}
			seen[turn.IncidentID] = true
		}
		card := items[turn.IncidentID]
		card["last_run_id"], card["running"] = turn.RunID, running(turn)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		id := rows[i].IncidentID
		if seen[id] {
			last = append(last, id)
			seen[id] = false
		}
	}
	out := []contract.Object{}
	for _, id := range last {
		out = append(out, items[id])
	}
	jsonResponse(w, 200, out)
}
func (s *Server) getIncident(w http.ResponseWriter, r *http.Request, id string) {
	rows, err := s.service.Memory.History(r.Context(), s.service.Owner, id)
	if err != nil {
		fail(w, 500, "暂时无法读取调查。")
		return
	}
	if len(rows) == 0 {
		fail(w, 404, "未找到当前配置下的调查。")
		return
	}
	turns := []contract.Object{}
	for _, row := range rows {
		item := s.jobView(row.RunID)
		if item == nil {
			item = turnView(row)
		}
		item["message_id"] = row.MessageID
		turns = append(turns, item)
	}
	jsonResponse(w, 200, contract.Object{"id": id, "title": title(question(rows[0])), "turns": turns})
}
func sourceCard(meta archive.Meta) contract.Object {
	name := contract.String(meta.Arguments["server"])
	if name == "" {
		name = meta.Tool
	}
	if name == "" {
		name = "工具原文"
	}
	return contract.Object{"id": meta.ID, "label": name, "tool": meta.Tool, "origin_turn": meta.Origin["seq"]}
}
func visibleSources(r engine.Report) []archive.Meta {
	var out []archive.Meta
	for _, item := range r.Sources {
		if item.Status == "ok" && (item.RawPath != "" || item.StorageVersion >= memory.SourceStorageVersion) {
			out = append(out, item)
		}
	}
	for _, item := range r.Historical {
		if strings.Contains(r.Body, item.ID) || slices.ContainsFunc(r.VerifiedEvidenceCards, func(card archive.EvidenceCard) bool { return card.SourceID == item.ID }) {
			out = append(out, item)
		}
	}
	return out
}
func (s *Server) preview(w http.ResponseWriter, r *http.Request, run, id string) {
	ctx := r.Context()
	turn, err := s.service.Memory.GetRun(ctx, s.service.Owner, run)
	var d engine.Delivery
	if err != nil || contract.Decode(turn.Delivery, &d) != nil {
		fail(w, 404, "本轮尚无已归档的证据。")
		return
	}
	candidates := visibleSources(d.Report)
	i := slices.IndexFunc(candidates, func(meta archive.Meta) bool { return meta.ID == id })
	if i < 0 {
		fail(w, 404, "此来源不属于本轮的证据。")
		return
	}
	meta := candidates[i]
	origin := turn
	if originID := contract.String(meta.Origin["run_id"]); originID != "" {
		if !memory.ValidRun(originID) {
			fail(w, 404, "证据归属无法核对。")
			return
		}
		origin, err = s.service.Memory.GetRun(ctx, s.service.Owner, originID)
		if err != nil || origin.IncidentID != turn.IncidentID {
			fail(w, 404, "证据归属无法核对。")
			return
		}
	}
	source, err := s.service.Memory.ReadOriginal(ctx, origin, meta, s.service.PythonReference)
	if err != nil {
		fail(w, 404, "无法读取这份原始回执。")
		return
	}
	preview, truncated, err := readPreviewBytes(source.Raw)
	if err != nil {
		fail(w, 404, "无法读取这份原始回执。")
		return
	}
	var chart contract.Object
	if !truncated {
		chart = publicChart(preview)
	}
	result := sourceCard(meta)
	result["preview"], result["truncated"], result["chart"] = preview, truncated, chart
	jsonResponse(w, 200, result)
}
func readPreview(path string) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false, errors.New("source is not a regular file")
	}
	return readPreviewReader(f)
}

func readPreviewBytes(raw []byte) (string, bool, error) {
	return readPreviewReader(bytes.NewReader(raw))
}

func readPreviewReader(r io.Reader) (string, bool, error) {
	reader := bufio.NewReader(r)
	var out strings.Builder
	for i := 0; i <= previewLimit; i++ {
		ch, _, err := reader.ReadRune()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false, err
		}
		if i == previewLimit {
			return out.String(), true, nil
		}
		out.WriteRune(ch)
	}
	return out.String(), false, nil
}
func publicChart(text string) contract.Object {
	var data contract.Object
	if contract.Decode([]byte(text), &data) != nil {
		return nil
	}
	body := contract.Map(contract.Map(data["structuredContent"])["data"])
	for _, c := range contract.List(body["charts"]) {
		chart := contract.Map(c)
		for _, line := range contract.List(chart["series"]) {
			points := []any{}
			finite := false
			for _, raw := range contract.List(contract.Map(line)["points"]) {
				pair := contract.List(raw)
				if len(pair) < 2 {
					continue
				}
				if _, ok := contract.Float(pair[0]); !ok {
					continue
				}
				_, value := contract.Float(pair[1])
				if pair[1] != nil && !value {
					continue
				}
				finite = finite || value
				points = append(points, pair[:2])
			}
			if finite {
				metric := contract.String(chart["metricKey"])
				if metric == "" {
					metric = "分钟曲线"
				}
				return contract.Object{"metric": metric, "unit": contract.String(chart["unit"]), "points": points[max(0, len(points)-2000):]}
			}
		}
	}
	return nil
}
