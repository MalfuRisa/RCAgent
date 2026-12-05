package intent

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

var relativeWindow = regexp.MustCompile(`(?:最近|过去|近)\s*(\d{1,3})\s*(分钟|小时|天)`)
var rfcTimestamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
var civilWindow = regexp.MustCompile(`(\d{4})[-年]\s*(\d{1,2})[-月]\s*(\d{1,2})(?:日|号)?[ T]+(\d{1,2}):(\d{2})\s*(?:—|–|~|～|至|到|-)\s*(?:(\d{4})[-年]\s*(\d{1,2})[-月]\s*(\d{1,2})(?:日|号)?[ T]+)?(\d{1,2}):(\d{2})`)
var explicitOffset = regexp.MustCompile(`(?:UTC|GMT)([+-])(\d{2}):(\d{2})`)

func textWindow(question string, now time.Time) contract.Window {
	asInt := func(s string) int { n, _ := strconv.Atoi(s); return n }
	if stamps := rfcTimestamp.FindAllString(question, 3); len(stamps) == 2 {
		w, _ := contract.ParseWindow(stamps[0], stamps[1])
		return w
	}
	normalized := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(question, " 年", "年"), " 月", "月"), " 日", "日")
	if date := civilWindow.FindStringSubmatch(normalized); len(date) > 0 {
		offset, ok := civilOffset(normalized)
		if !ok {
			return contract.Window{}
		}
		parse := func(y, m, d, h, min int) (time.Time, bool) {
			at := time.Date(y, time.Month(m), d, h, min, 0, 0, time.FixedZone("stated", offset))
			year, month, day := at.Date()
			return at, year == y && int(month) == m && day == d && at.Hour() == h && at.Minute() == min
		}
		y, m, d := asInt(date[1]), asInt(date[2]), asInt(date[3])
		start, startOK := parse(y, m, d, asInt(date[4]), asInt(date[5]))
		if date[6] != "" {
			y, m, d = asInt(date[6]), asInt(date[7]), asInt(date[8])
		}
		end, endOK := parse(y, m, d, asInt(date[9]), asInt(date[10]))
		w := contract.Window{Start: start.Unix(), End: end.Unix()}
		if startOK && endOK && w.Valid() {
			return w
		}
		return contract.Window{}
	}
	if relative := relativeWindow.FindAllStringSubmatch(question, 2); len(relative) == 1 {
		units := map[string]time.Duration{"分钟": time.Minute, "小时": time.Hour, "天": 24 * time.Hour}
		length := time.Duration(asInt(relative[0][1])) * units[relative[0][2]]
		if length > 0 && length <= 365*24*time.Hour {
			return contract.Window{Start: now.Add(-length).Unix(), End: now.Unix()}
		}
	}
	return contract.Window{}
}

func civilOffset(text string) (int, bool) {
	if strings.Contains(text, "北京时间") || strings.Contains(text, "上海时间") || strings.Contains(text, "Asia/Shanghai") || strings.Contains(text, "东八区") {
		return 8 * 60 * 60, true
	}
	if parts := explicitOffset.FindStringSubmatch(text); len(parts) != 0 {
		hour, _ := strconv.Atoi(parts[2])
		minute, _ := strconv.Atoi(parts[3])
		if hour > 14 || minute >= 60 || (hour == 14 && minute != 0) {
			return 0, false
		}
		seconds := (hour*60 + minute) * 60
		if parts[1] == "-" {
			seconds = -seconds
		}
		return seconds, true
	}
	return 0, strings.Contains(text, "UTC") || strings.Contains(text, "GMT")
}
