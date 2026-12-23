package intent

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/llm"
	"github.com/MalfuRisa/RCAgent-Go/internal/memory"
)

type Kind string

const (
	Direct   Kind = "direct_metrics"
	Temporal Kind = "temporal_comparison"
	Open     Kind = "open_investigation"
	Local    Kind = "local_followup"
)

type Card struct {
	Kind                 Kind            `json:"kind"`
	Client               string          `json:"client"`
	Servers              []string        `json:"servers"`
	Metrics              []string        `json:"metrics"`
	Dataset              string          `json:"dataset,omitempty"`
	Granularity          string          `json:"granularity"`
	WindowAction         string          `json:"window_action"`
	ResolvedWindow       contract.Window `json:"resolved_window"`
	RequiredChecks       []string        `json:"required_checks"`
	MissingClarification string          `json:"missing_clarification,omitempty"`
	Explore              bool            `json:"explore,omitempty"`
	AnchorServer         string          `json:"anchor_server,omitempty"`
	Anchor               string          `json:"anchor,omitempty"`
	FocusServer          string          `json:"focus_server,omitempty"`
	Minute               int64           `json:"minute,omitempty"`
	MinuteOffset         int             `json:"minute_offset,omitempty"`
	Statistic            string          `json:"statistic,omitempty"`
	JoinFamilies         bool            `json:"join_families,omitempty"`
	CalculationRequired  bool            `json:"calculation_required,omitempty"`
	Structured           bool            `json:"-"`
}

type Prior struct {
	Scope       memory.Scope
	Card        Card
	Paths       []string
	Minute      int64
	Tail        []contract.Object
	Interrupted *Card `json:"interrupted_intent,omitempty"`
}

const cardRules = `只输出紧凑单行 JSON，省略空值。kind 为 direct_metrics、temporal_comparison、open_investigation 或 local_followup。client 字符串，servers/metrics 字符串数组。只用原题或历史确认的全名。服务路径 dataset=app-path，普通响应时延=server_response_time。granularity 为 window 或 minute。window_action 默认 inherit，另可 narrow/replace/refresh。只有改窗需填 resolved_window={start,end} Unix 秒。关键歧义填 missing_clarification。
required_checks 为字符串数组。开放摸排未点名服务时留空。峰值用 peak；明确要峰值和相邻多个值才用 peak_and_adjacent；形态 shape；曲线 curve；单分钟 minute。同刻升降用 same_minute_direction：“A 达峰时 B 的升降”设 anchor=peak、anchor_server=A、focus_server=B，均为全名。“峰值前一分钟呢”仅用 minute、anchor=peak、minute_offset=-1。“刚说的那一分钟”用 minute、anchor=previous。明确给出绝对时刻才用 anchor=absolute 和 Unix 秒。纠正为“达峰当分钟”时重新设 anchor=peak、minute_offset=0，即使还要和前一分钟比。已有路径追问用 local_followup，需要新路径用 temporal_comparison。跨源联查设 join_families=true。需要对已观测曲线/样本做筛选、排除极值、聚合、对比（delta/ratio/change_pct）或单位换算等二次计算时，设 calculation_required=true。`

var fullDate = regexp.MustCompile(`(?:\d{4}-\d{2}-\d{2}|\d{4}年\d{1,2}月\d{1,2}日)`)
var zone = regexp.MustCompile(`(?:[+-][0-1]\d:[0-5]\d|\dZ\b|UTC\b|Asia/Shanghai|北京时间|上海时间|东八区)`)
var peakPreviousMinute = regexp.MustCompile(`^(?:刚才的)?(?:峰值|峰)前(?:一|1)分钟(?:呢|是多少|的值是多少)?[？?。！!]*$`)
var percentileQueries = map[string]*regexp.Regexp{
	"percentile95": regexp.MustCompile(`(?i)\b(?:p95|percentile95)\b|95\s*(?:%\s*)?分位`),
	"percentile99": regexp.MustCompile(`(?i)\b(?:p99|percentile99)\b|99\s*(?:%\s*)?分位`),
}

var calculationQueries = []*regexp.Regexp{
	regexp.MustCompile(`(?:去掉|剔除|排除).{0,20}(?:最高|最大|最慢|最低|最小|前.{0,6}个|峰值)`),
	regexp.MustCompile(`(?:剩下|剩余|其余|剔除后|排除后|筛选后).{0,20}(?:平均|均值|总和|求和|最大|最小)`),
	regexp.MustCompile(`(?:下降|上升|降低|升高|减少|增加|变化).{0,8}(?:百分比|百分之|比例)`),
	regexp.MustCompile(`变化率|加权平均|请求加权|单位换算|(?:换算|转换)(?:成|为)`),
	regexp.MustCompile(`(?i)(?:exclude|excluding|drop|filter out).{0,24}(?:highest|slowest|lowest)|change_pct|percentage change|weighted (?:mean|average)`),
}

func detectCalculationRequired(question string) bool {
	for _, p := range calculationQueries {
		if p.MatchString(question) {
			return true
		}
	}
	return false
}

var evidenceChecks = []string{"scope_value", "peak", "peak_and_adjacent", "minute", "same_minute_direction",
	"single_direction", "shape", "synchrony", "curve", "coverage", "rate_at_peak"}

func Resolve(ctx context.Context, model llm.Model, in contract.Input, prior Prior, dictionary Dictionary) (Card, memory.Scope, error) {
	scope := prior.Scope
	for _, item := range []struct {
		key  string
		name *string
	}{
		{"target_cluster", &scope.Cluster}, {"target_namespace", &scope.Namespace}, {"target_resource", &scope.Resource},
	} {
		if v, ok := in[item.key].(string); ok {
			*item.name = strings.TrimSpace(v)
		}
	}
	explicit, err := in.Window()
	if err != nil {
		card := Card{MissingClarification: "请补充完整的查询起止时间，使用 Unix 秒或带日期和时区的时间。"}
		return card, scope, nil
	}
	if !explicit.Valid() && in.HasProse() {
		explicit = textWindow(in.Question(), time.Now())
	}
	if explicit.Valid() {
		scope.Window = explicit
	}
	if card, ok := directCard(in, prior, scope); ok {
		return card, scope, nil
	}
	desc := contract.Object{"question": in.Question(), "input_scope": scope, "has_explicit_window": explicit.Valid(),
		"prior": prior, "concepts": dictionary.Matches(in.Question())}
	payload, _ := contract.JSON(desc)
	answer, modelErr := model.Complete(ctx, llm.Fast, llm.Request{Purpose: "intent", JSONOnly: true,
		Messages: []llm.Message{{Role: "system", Content: cardRules}, {Role: "user", Content: string(payload)}}})
	var card Card
	if modelErr == nil {
		if len(answer.Calls) != 0 {
			modelErr = errors.New("intent resolver returned tool calls")
		} else {
			card, modelErr = decodeCard(answer.Text)
		}
	}
	if modelErr != nil {
		card = Card{Kind: Open, Granularity: "window", WindowAction: "inherit", Client: scope.Resource}
	}
	if prior.Interrupted != nil {
		switch {
		case modelErr != nil:
			card.MissingClarification = "请确认要续查的对象和时间窗。"
		case card.MissingClarification == "":
			// A bare continuation confirms the unambiguous interrupted scope.
			candidate := *prior.Interrupted
			card = candidate
			card.WindowAction = "inherit"
			card.RequiredChecks = slices.Clone(candidate.RequiredChecks)
			card.Metrics = slices.Clone(candidate.Metrics)
		}
	}
	if card.Client != "" && !dictionary.hasDataset(card.Dataset) && !KnownName(in.Question(), card.Dataset) {
		card.Dataset = ""
	}
	card = validate(card, in, prior, scope, explicit)
	scope.Window = card.ResolvedWindow
	return card, scope, modelErr
}

func directCard(in contract.Input, prior Prior, scope memory.Scope) (Card, bool) {
	query := contract.Map(in["metric_query"])
	if query == nil || len(prior.Tail) != 0 || !scope.Window.Valid() || in.HasProse() {
		return Card{}, false
	}
	card := Card{Kind: Direct, Client: contract.String(query["client"]), Servers: contract.Strings(query["servers"]),
		Metrics: contract.Strings(query["metrics"]), Dataset: contract.String(query["dataset"]),
		Granularity: "window", WindowAction: "replace", ResolvedWindow: scope.Window, Statistic: contract.String(query["statistic"]),
		RequiredChecks: []string{"scope_value"}, Structured: true}
	if card.Dataset != "app-path" || !validName(card.Client) || len(card.Servers) != 1 ||
		!validName(card.Servers[0]) || len(card.Metrics) != 1 || !validName(card.Metrics[0]) ||
		(query["granularity"] != nil && query["granularity"] != "window") {
		return Card{}, false
	}
	if !slices.Contains([]string{"max", "min", "avg", "last", "sum", "value"}, card.Statistic) {
		card.Statistic = "last"
	}
	return card, true
}

func validate(c Card, in contract.Input, prior Prior, scope memory.Scope, explicit contract.Window) Card {
	question := in.Question()
	if !explicit.Valid() && scope == prior.Scope && peakPreviousMinute.MatchString(strings.TrimSpace(question)) {
		if neighbor, ok := previousPeakMinute(prior); ok {
			return neighbor
		}
	}
	if !slices.Contains([]Kind{Direct, Temporal, Open, Local}, c.Kind) {
		c.Kind = Open
	}
	if c.Granularity != "minute" {
		c.Granularity = "window"
	}
	if !slices.Contains([]string{"inherit", "narrow", "replace", "refresh"}, c.WindowAction) {
		c.WindowAction = "inherit"
	}
	if explicit.Valid() && c.WindowAction == "narrow" && prior.Scope.Window.Valid() && !prior.Scope.Window.Contains(explicit) {
		c.MissingClarification = "新时间窗超出原范围。请确认要替换查询窗，还是缩小到原窗以内。"
	}
	known := append(slices.Clone(prior.Paths), prior.Card.Client, scope.Resource, scope.Cluster, scope.Namespace)
	if prior.Interrupted != nil {
		known = append(known, prior.Interrupted.Client)
		known = append(known, prior.Interrupted.Servers...)
	}
	for _, key := range []string{"client", "server", "target_resource"} {
		known = append(known, contract.String(in[key]))
	}
	query := contract.Map(in["metric_query"])
	known = append(known, contract.String(query["client"]))
	known = append(known, contract.Strings(query["servers"])...)
	authorized := func(name string) bool {
		return validName(name) && (slices.Contains(known, name) || mentions(question, name))
	}
	if c.Client == "" && validName(scope.Resource) &&
		(strings.Contains(question, "该客户端") || strings.Contains(question, "这个客户端") || strings.Contains(question, "此客户端")) {
		c.Client = scope.Resource
	}
	if !authorized(c.Client) {
		c.Explore = c.Explore || c.Client != ""
		c.Client = ""
	}
	servers := []string{}
	for _, name := range c.Servers {
		if authorized(name) {
			if !slices.Contains(servers, name) {
				servers = append(servers, name)
			}
		} else {
			c.Explore = true
		}
	}
	c.Servers = servers
	if c.Kind == Open && explicit.Valid() && c.Client != "" && len(servers) == 0 &&
		(strings.Contains(question, "各服务") || strings.Contains(question, "各条路径")) &&
		strings.Contains(c.MissingClarification, "服务") {
		// The user explicitly requested discovery across the client scope.
		c.MissingClarification = ""
	}
	if !authorized(c.AnchorServer) {
		c.AnchorServer = ""
	}
	if !slices.Contains(servers, c.FocusServer) {
		c.FocusServer = ""
	}
	if !slices.Contains([]string{"peak", "previous", "absolute", ""}, c.Anchor) {
		c.Anchor = ""
	}
	// Evidence checks are executable operations; the concept dictionary also
	// contains navigation hints such as latency and suggested percentiles.
	c.RequiredChecks = slices.DeleteFunc(c.RequiredChecks, func(check string) bool {
		return !slices.Contains(evidenceChecks, check)
	})
	if c.Kind == Open {
		c.Metrics = slices.DeleteFunc(c.Metrics, func(metric string) bool {
			pattern := percentileQueries[metric]
			return pattern != nil && !pattern.MatchString(question) && !slices.Contains(prior.Card.Metrics, metric)
		})
	}
	applyExplicitPeakChecks(&c, question)
	if c.Anchor == "" && c.Minute == 0 && slices.Contains(c.RequiredChecks, "peak") && slices.Contains(c.RequiredChecks, "minute") {
		c.Anchor = "peak"
	}
	for _, check := range c.RequiredChecks {
		switch check {
		case "peak", "peak_and_adjacent", "same_minute_direction", "shape", "synchrony":
			c.Granularity = "minute"
			if c.Kind == Direct {
				c.Kind = Temporal
			}
		}
	}
	if !slices.Contains([]string{"max", "min", "avg", "last", "sum", "value"}, c.Statistic) {
		c.Statistic = "last"
	}
	if c.WindowAction == "narrow" && !explicit.Valid() {
		if !scope.Window.Contains(c.ResolvedWindow) || !statedWindow(question, c.ResolvedWindow) {
			c.MissingClarification = "请给出要缩小到的准确起止时间（含日期和时区）。"
		}
	} else if c.WindowAction == "replace" && !explicit.Valid() {
		if !statedWindow(question, c.ResolvedWindow) {
			c.MissingClarification = "请给出新查询窗的起止日期、时间和时区。"
		}
	} else {
		c.ResolvedWindow = scope.Window
	}
	if !c.ResolvedWindow.Valid() && c.MissingClarification == "" {
		c.MissingClarification = "要查哪个时间段？请提供起止日期、时间和时区。"
	}
	if c.Explore && c.Kind != Open && c.MissingClarification == "" {
		c.MissingClarification = "请确认要查的客户端和服务全名。"
	}
	if detectCalculationRequired(question) {
		c.CalculationRequired = true
	}
	hasPrior := len(prior.Tail) > 0 || len(prior.Paths) > 0 || prior.Interrupted != nil
	if c.Kind == Local && c.CalculationRequired && len(c.RequiredChecks) == 0 {
		c.Granularity = "window"
	}
	historyOnly := c.Kind == Local && c.Granularity == "window" && c.WindowAction == "inherit" && len(c.RequiredChecks) == 0 && (len(prior.Tail) > 0 || (c.CalculationRequired && hasPrior))
	if c.Kind != Open && !historyOnly && (c.Client == "" || len(c.Servers) == 0 || len(c.Metrics) == 0) && c.MissingClarification == "" {
		c.MissingClarification = "请确认客户端、服务全名和要查看的指标。"
	}
	if c.Kind == Direct && c.Granularity == "window" && len(c.RequiredChecks) == 0 {
		c.RequiredChecks = []string{"scope_value"}
	}
	if c.Kind != Open && c.Granularity == "minute" && len(c.RequiredChecks) == 0 && !c.CalculationRequired {
		c.RequiredChecks = []string{"curve"}
	}
	if c.Dataset == "" && c.Client != "" {
		c.Dataset = "app-path"
	}
	return c
}

func previousPeakMinute(prior Prior) (Card, bool) {
	card := prior.Card
	if !prior.Scope.Window.Valid() || !validName(card.Client) || len(card.Servers) != 1 || len(card.Metrics) != 1 ||
		!slices.Contains(prior.Paths, card.Servers[0]) {
		return Card{}, false
	}
	return Card{Kind: Local, Client: card.Client, Dataset: card.Dataset, Servers: slices.Clone(card.Servers),
		Metrics: slices.Clone(card.Metrics), Granularity: "minute", RequiredChecks: []string{"minute"},
		Anchor: "peak", AnchorServer: card.Servers[0], MinuteOffset: -1, Statistic: card.Statistic,
		WindowAction: "inherit", ResolvedWindow: prior.Scope.Window}, true
}

func jsonBody(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```") {
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "```"))
		}
	}
	return text
}

func statedWindow(question string, w contract.Window) bool {
	return w.Valid() && ((fullDate.MatchString(question) && zone.MatchString(question)) ||
		(mentions(question, strconv.FormatInt(w.Start, 10)) && mentions(question, strconv.FormatInt(w.End, 10))))
}

func validName(name string) bool {
	return name != "" && name == strings.TrimSpace(name) && len(name) <= 256 && !strings.ContainsAny(name, "\r\n\x00")
}

func KnownName(text, name string, prior ...string) bool {
	return validName(name) && (slices.Contains(prior, name) || mentions(text, name))
}

func mentions(text, name string) bool {
	word := func(c byte) bool {
		return c == '-' || c == '_' || c == '.' || c == ':' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	for index := strings.Index(text, name); index >= 0; index = strings.Index(text, name) {
		end := index + len(name)
		if (index == 0 || !word(text[index-1])) && (end == len(text) || !word(text[end])) {
			return true
		}
		text = text[end:]
	}
	return false
}
