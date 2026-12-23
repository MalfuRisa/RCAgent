package engine

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
)

// Recognize the explicit extreme-count filter in a trimmed-mean question.
// Only the signed count is compared. The calculator owns sample selection.
var smallCounts = map[string]int{"一": 1, "二": 2, "两": 2, "三": 3, "四": 4, "五": 5, "六": 6, "七": 7, "八": 8, "九": 9, "十": 10}
var extremeCount = regexp.MustCompile(`(最高|最大|最慢|最低|最小|最快|highest|slowest|lowest)\s*的?\s*(\d+|[一二两三四五六七八九十]+)`)
var percentGoal = regexp.MustCompile(`百分之|百分比|变化率|下降比例|降幅|增长率|change_pct|percentage change`)
var meanGoal = regexp.MustCompile(`平均|均值|average|mean`)
var trimGoal = regexp.MustCompile(`剔除|去掉|排除|exclude|excluding|drop|filter out`)

func matchesTrim(q string, v archive.CalcResult) bool {
	if !trimGoal.MatchString(q) {
		return true
	}
	m := extremeCount.FindStringSubmatch(q)
	if m == nil {
		return v.ExcludedCount > 0
	}
	n, err := strconv.Atoi(m[2])
	if err != nil {
		n = smallCounts[m[2]]
	}
	if n <= 0 {
		return false
	}
	if v.ExcludedCount != n || v.FilteredCount+n != v.RawCount {
		return false
	}
	switch m[1] {
	case "最低", "最小", "最快", "lowest":
		return v.ExcludedLowest == n
	default:
		return v.ExcludedHighest == n
	}
}

func weightedMean(q string) bool {
	return meanGoal.MatchString(q) && (strings.Contains(q, "加权") || strings.Contains(q, "weighted "))
}

// Called under r.mu. Check the operands of the final operation, not the
// number of successful tool calls. An unrelated average proves nothing.
func (r *investigation) calculationComplete() bool {
	q := strings.ToLower(r.input.Question())
	pct, avg := percentGoal.MatchString(q), meanGoal.MatchString(q)
	if weightedMean(q) {
		return false
	}
	for _, v := range r.calculations {
		if !pct {
			if !avg || v.Operation == "avg" && matchesTrim(q, v) {
				return true
			}
			continue
		}
		if v.Operation != "change_pct" || len(v.References) != 2 {
			continue
		}
		if !avg {
			return true
		}
		cur := r.calculations[v.References[0].CalculationID]
		base := r.calculations[v.References[1].CalculationID]
		if cur.Operation != "avg" || base.Operation != "avg" || cur.Metric != base.Metric || cur.Path != base.Path {
			continue
		}
		if !trimGoal.MatchString(q) {
			return true
		}
		if len(cur.References) == 0 || len(base.References) == 0 || cur.References[0].SourceID != base.References[0].SourceID || cur.References[0].Pointer != base.References[0].Pointer {
			continue
		}
		if matchesTrim(q, cur) && base.FilteredCount == base.RawCount && cur.Window == base.Window && cur.RawCount == base.RawCount {
			return true
		}
	}
	return false
}
