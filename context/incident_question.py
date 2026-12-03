"""Resolve the current question against the last delivered investigation scope."""

import re
from datetime import datetime, timedelta, timezone

from models.native_tasks import explicit_question_window, original_window
from workspace.evidence_questions import NAME, OPEN_GOAL, question_client, requested_metrics


BEIJING = timezone(timedelta(hours=8))
DESTINATION = re.compile(rf"(?:到|访问|至)\s*(?P<server>{NAME})")
EXPLICIT_CLIENT = re.compile(rf"从\s*(?P<client>{NAME})\s*(?:到|访问|至)")
PEAK_BEFORE = re.compile(r"(?:峰值?前|达峰前)(?:的)?一(?:个)?分钟")
PEAK_NOW = re.compile(r"达峰\s*(?:当分钟|的?那一分钟|时)|峰值\s*(?:当分钟|的?那一分钟)")
SAME_MINUTE = re.compile(r"刚(?:才|说|查|回答)|同一(?:个)?分钟|那一分钟|当时")
REFRESH = re.compile(r"刷新|重新(?:取数|查|获取)|再取一次")
CURRENT = re.compile(r"现在|此刻|实时|过去\s*\d+|最近\s*\d+")
EXPLICIT_WINDOW = re.compile(r"另一个窗口|换(?:到|个|一下)?(?:时间窗|窗口)|(?:时间窗|窗口)\s*缩(?:为|到|至)")
CLOCK = r"(?:[01]?\d|2[0-3]):[0-5]\d"
CLOCK_WITH_SECONDS = rf"{CLOCK}(?::[0-5]\d)?"
CLOCK_RANGE = re.compile(rf"(?<![\d:])(?P<start>{CLOCK_WITH_SECONDS})\s*[–—~～至-]\s*(?P<end>{CLOCK_WITH_SECONDS})(?![\d:])")
MINUTE_CLOCK = re.compile(rf"(?<![\d:]){CLOCK}(?![\d:])")
DATE_OR_ZONE = re.compile(r"\d{1,4}\s*年|\d{1,2}\s*月\s*\d{1,2}\s*日|\d{4}-\d{2}-\d{2}|今天|昨天|昨晚|明天|UTC|GMT", re.I)
CLIENT_UNSET = "请明确客户端和访问方向，我可以据此核对对应路径。"
ANCHOR_UNSET = "请明确要用哪一条路径的峰值，或给出要对比的具体分钟。"


def user_question(state):
    return str(state.get("incident_text") or state.get("task") or state.get("app_summary") or "")


def window_dict(window):
    return {"start": window.start, "end": window.end} if window else None


def name_positions(text, names):
    """A short component is an alias only when uniquely identified among known endpoints."""
    matches = {}
    for name in names:
        full = re.search(rf"(?<![\w./:@-]){re.escape(name)}(?![A-Za-z0-9_./:@-])", text, re.ASCII)
        if full:
            matches[name] = full.start()
    for alias in re.findall(NAME, text):
        hits = [name for name in names if alias in re.split(r"[-._/]", name)]
        if len(hits) == 1 and hits[0] not in matches:
            matches[hits[0]] = text.find(alias)
    return matches


def select_anchor(text, marker, paths, focus):
    mentions = name_positions(text[:marker.start()], paths)
    if mentions:
        return max(mentions, key=mentions.get)
    return focus or (paths[0] if len(paths) == 1 else None)


def relative_window(text):
    match = re.search(r"(?:最近|过去)\s*(\d{1,3})\s*(分钟|小时)", text)
    if not match:
        return None
    end = int(datetime.now(BEIJING).timestamp()) // 60 * 60
    duration = int(match[1]) * (3600 if match[2] == "小时" else 60)
    return {"start": end - duration, "end": end} if duration else None


def clock_on(day, value):
    hour, minute, second = (list(map(int, value.split(":"))) + [0])[:3]
    return day.replace(hour=hour, minute=minute, second=second, microsecond=0)


def within_previous_day(previous_window, interval):
    if not previous_window:
        return None
    day = datetime.fromtimestamp(previous_window["start"], BEIJING)
    if day.date() != datetime.fromtimestamp(previous_window["end"], BEIJING).date():
        return None
    start = int(clock_on(day, interval["start"]).timestamp())
    end = int(clock_on(day, interval["end"]).timestamp())
    return {"start": start, "end": end} if start < end else None


def minute_in(window, clock):
    start = datetime.fromtimestamp(window["start"], BEIJING)
    instant = clock_on(start, clock)
    if instant < start:
        instant += timedelta(days=1)
    t = int(instant.timestamp())
    return t if t <= window["end"] < t + 86400 else None


def inherited_state(state, previous, question, current):
    inherited = dict(state)
    scope = previous.get("scope", {})
    for key in ("target_namespace", "target_cluster", "target_resource"):
        if key not in inherited and scope.get(key):
            inherited[key] = scope[key]
    client_match = EXPLICIT_CLIENT.search(question)
    client = question_client(question) or (client_match["client"] if client_match else None)
    if client:
        inherited["target_resource"] = client
    if "query_window" in state:
        checked = original_window(state["query_window"])
        return inherited, client, window_dict(checked), checked is None
    try:
        explicit = window_dict(explicit_question_window(question))
    except ValueError:
        return inherited, client, None, True
    if explicit:
        return inherited, client, explicit, False
    intervals = list(CLOCK_RANGE.finditer(question))
    if intervals:
        window = None
        if len(intervals) == 1 and not DATE_OR_ZONE.search(question):
            window = within_previous_day(scope.get("query_window"), intervals[0])
        return inherited, client, window, window is None
    if current:
        return inherited, client, relative_window(question), False
    if EXPLICIT_WINDOW.search(question):
        return inherited, client, None, True
    return inherited, client, scope.get("query_window"), False


def resolve(state, previous):
    question = user_question(state)
    current, refresh = bool(CURRENT.search(question)), bool(REFRESH.search(question))
    inherited, client, window, invalid_window = inherited_state(state, previous, question, current)
    scope = {key: inherited[key] for key in ("target_cluster", "target_namespace", "target_resource") if inherited.get(key)}
    scope["query_window"] = window
    if window:
        inherited["query_window"] = window
    previous_scope = previous.get("scope", {})
    same_target = all(scope.get(key) == previous_scope.get(key) for key in ("target_cluster", "target_namespace", "target_resource"))
    client = client or (previous.get("client") if same_target else None)
    if not client and ("客户端" in question or (previous.get("client") and state.get("target_resource"))):
        client = scope.get("target_resource")
    old_paths = previous.get("paths", []) if same_target else []
    paths = list(dict.fromkeys(match["server"] for match in DESTINATION.finditer(question)))
    names = name_positions(question, old_paths)
    if not paths and names:
        paths = sorted(names, key=names.get)
    prior_focus = previous.get("focus") if same_target else None
    last_minute = previous.get("minute")
    previous_minute = last_minute if (same_target and window and last_minute is not None
                                     and window["start"] <= last_minute <= window["end"]) else None
    known = list(dict.fromkeys(old_paths + paths))
    focus = paths[-1] if paths else prior_focus
    result = {
        "scope": scope, "client": client, "paths": known, "focus": focus,
        "minute": previous_minute, "refresh": refresh or current,
        "peak_target": previous.get("peak_target") if same_target else None,
        "metric": previous.get("metric") if same_target else None,
    }
    if invalid_window:
        result["clarify"] = "请提供明确的起止时间及其时区，以便按新窗口查询。"
        return inherited, result
    if OPEN_GOAL.search(question):
        return inherited, result

    requested = requested_metrics(question)
    metric = requested[0] if len(requested) == 1 else previous.get("metric") if not requested and same_target else None
    if requested:
        result["metric"] = metric
    if not metric or re.search(r"峰后|分别.{0,12}峰值|两个服务汇总", question):
        return inherited, result
    result["metric"] = metric
    anchor, mode, compare = None, None, None
    peak_before, peak_now = PEAK_BEFORE.search(question), PEAK_NOW.search(question)
    if peak_before or peak_now:
        marker = peak_before or peak_now
        # A separate question about relative position alone can inherit a delivered peak referent.
        inherited_anchor = prior_focus if "它" in question[:marker.start()] else result["peak_target"] or prior_focus
        anchor = select_anchor(question, marker, known, inherited_anchor)
        mode = "peak_before" if peak_before else "peak"
        if not anchor and len(paths) == 1:
            anchor = paths[0]
    elif len(paths) == 1 and re.search(r"峰值[是为]|最高(?:值|的一分钟)|哪一分钟", question) and "分钟" in question:
        mode, anchor = "peak", paths[0]
    elif previous and (SAME_MINUTE.search(question) and re.search(r"分钟|它是多少", question) or refresh):
        mode = "minute"
    elif len(paths) == 1 and re.search(r"分钟(?:时序|曲线)|每分钟", question):
        mode = "series"

    explicit_clocks = MINUTE_CLOCK.findall(CLOCK_RANGE.sub("", question))
    if mode not in {"peak", "peak_before"} and len(explicit_clocks) == 1 and window:
        minute = minute_in(window, explicit_clocks[0])
        if minute is None:
            result["clarify"] = "该时刻无法在当前窗口唯一定位，请给出所在日期或调整查询窗口。"
            return inherited, result
        result["minute"], mode = minute, "minute"
    elif mode == "minute" and len(explicit_clocks) > 1:
        return inherited, result
    if not mode or not window:
        return inherited, result
    if mode.startswith("peak") and not anchor and previous:
        result["clarify"] = ANCHOR_UNSET
        return inherited, result
    both = bool(re.search(r"(?:两|这两)条路径|两路|分别(?:是|各)", question))
    if both:
        if len(known) != 2:
            result["clarify"] = "请明确要对比的两条有向路径。"
            return inherited, result
        paths = known
    else:
        paths = paths or ([anchor or focus] if anchor or focus else [])
    if not paths:
        result["clarify"] = "请明确要查询哪一条路径。" if mode == "minute" else ANCHOR_UNSET
        return inherited, result
    if not client or client in paths:
        if previous:
            result["clarify"] = CLIENT_UNSET
        return inherited, result
    if mode == "minute" and result["minute"] is None:
        result["clarify"] = "请给出要查询的具体分钟，或说明要用哪条路径的峰值作为参照。"
        return inherited, result
    if both and re.search(r"上一分钟|前一分钟", question) and re.search(r"升|降|涨|跌|变化", question):
        suffix = re.split(r"各是多少|分别是多少|[？?]", question.rstrip("？?。"))[-1]
        mentioned = name_positions(suffix, paths)
        compare = next(iter(mentioned)) if len(mentioned) == 1 else None
        if compare is None:
            result["clarify"] = "请明确哪一条路径要与上一分钟比较。"
            return inherited, result
    needs_curve = bool(re.search(r"曲线|分钟时序", question))
    result.update(mode=mode, required_paths=paths, anchor=anchor, compare=compare, needs_curve=needs_curve,
                  peak_target=anchor or (previous.get("peak_target") if same_target else None))
    if both:
        result["focus"] = None
    elif mode in {"peak", "peak_before"}:
        result["focus"] = anchor
    if PEAK_NOW.search(question) and re.search(r"我(?:想|指)|更正|改", question):
        result["correction"] = {"anchor": anchor, "previous_minute": previous_minute}
    return inherited, result
