package replay

import (
	"fmt"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
)

func baseline(dir string, f fixture, t turnFixture) Metrics {
	var m Metrics
	for _, r := range t.Receipts {
		m.MCP++
		if r.Family == "business" && mcp.IsData(mcp.Business, r.Tool) {
			m.Business++
		}
	}
	if want, ok := queryCount(f.Expected["business_queries"], t.Turn); ok {
		m.Business = want
	}
	if want, ok := queryCount(f.Expected["all_mcp_calls"], t.Turn); ok {
		m.MCP = want
	}
	if path := f.References["verification"]; path != "" {
		var data struct {
			Turns []struct {
				Seq     int
				Elapsed *float64 `json:"cli_seconds"`
				Rounds  *int     `json:"model_rounds_sent"`
				Input   *int64   `json:"input_tokens"`
				Output  *int64   `json:"output_tokens"`
				HitRate *float64 `json:"cache_hit_rate"`
			}
		}
		if decodeFile(dir, path, &data) == nil {
			for _, v := range data.Turns {
				if v.Seq == t.Turn {
					m.Seconds, m.Rounds, m.Input, m.Output, m.HitRate = v.Elapsed, v.Rounds, v.Input, v.Output, v.HitRate
				}
			}
		}
	}
	return m
}
func queryCount(values any, seq int) (int, bool) {
	rows := contract.List(values)
	if seq < 1 || seq > len(rows) {
		return 0, false
	}
	n, ok := contract.Int(rows[seq-1])
	return int(n), ok
}
func scoreCount(r CaseResult) (int, int) {
	pass := 0
	for _, c := range r.Checks {
		if c.Passed {
			pass++
		}
	}
	return pass, len(r.Checks)
}
func comparison(result Result) string {
	var report strings.Builder
	report.WriteString("# RCAgent-Go 离线回放对照\n\n")
	fmt.Fprintf(&report, "固定案例通过 %d / %d。Go 取数通过本机 HTTP MCP 回放。Python 基线来自同一离线包中的验收记录，缺失字段标为「缺」。\n\n", result.Passed, result.Total)
	if result.Mode == "scripted_model" {
		report.WriteString("Go 端到端计时包含准入、编排、回放和写盘，模型为脚本。Python 的已记录耗时包含真实模型和内网取数。两列用于观察执行和调用次数，无法据此推算线上性能差值。脚本模型不返回 Token 或缓存用量。\n\n")
	} else {
		report.WriteString("Go 用配置好的模型解析问题、选择录制查询并成稿。模型收到该轮可回放的参数清单，用量由接口响应提供。Python 数据来自同批原始验收，运行环境与传输路径可能不同。\n\n")
	}
	report.WriteString("## 每轮实测\n\n表中每个单元格按 Go / Python 排列。\n\n")
	report.WriteString("| 案例 | 轮次 | 用时（秒） | 模型轮次 | 输入 Token | 输出 Token | 缓存命中率 | 业务取数 | 全部 MCP 调用 |\n")
	report.WriteString("| --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, c := range result.Cases {
		for _, t := range c.Turns {
			g, p := t.Go, t.Python
			fmt.Fprintf(&report, "| %s | %d | %s / %s | %s / %s | %s / %s | %s / %s | %s / %s | %d / %d | %d / %d |\n",
				c.ID, t.Seq, decimal(g.Seconds), decimal(p.Seconds), show(g.Rounds), show(p.Rounds), show(g.Input), show(p.Input),
				show(g.Output), show(p.Output), percentage(g.HitRate), percentage(p.HitRate), g.Business, p.Business, g.MCP, p.MCP)
		}
	}
	report.WriteString("\n## 事实核对\n")
	for _, c := range result.Cases {
		pass, total := scoreCount(c)
		fmt.Fprintf(&report, "\n### %s · %d/%d\n\n", c.ID, pass, total)
		for _, check := range c.Checks {
			status := "通过"
			if !check.Passed {
				status = "未通过"
			}
			fmt.Fprintf(&report, "- %s — %s\n", status, check.Name)
		}
	}
	return report.String()
}
func decimal(v *float64) string {
	if v == nil {
		return "缺"
	}
	return fmt.Sprintf("%.3f", *v)
}
func percentage(v *float64) string {
	if v == nil {
		return "缺"
	}
	return fmt.Sprintf("%.1f%%", *v*100)
}
func show[T int | int64](v *T) string {
	if v == nil {
		return "缺"
	}
	return fmt.Sprint(*v)
}
