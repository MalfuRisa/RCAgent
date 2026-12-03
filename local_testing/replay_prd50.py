"""PRD50 product-graph replay using the 11/24 HTTP receipts and a scripted model."""

import argparse
import json
from pathlib import Path

from .replay_prd46 import SIMPLE_GRAPH, chunk, replay_case, simple_script


HERE = Path(__file__).resolve().parent
ORIGINAL = HERE.parent / "var/http-live-20261124/round-01"
CASES = HERE / "intranet_acceptance/cases"
NODE = "k8s-10-44-56-107"
FRONT = "frontend"
OPERATOR = "clickhouse-operator-altinity-clickhouse-operator-metrics"
HISTORY = "insights_metric_history"
METRIC = "server_response_time"


def read(path):
    return json.loads(path.read_text(encoding="utf-8"))


def receipt(name, tool, *, empty=False):
    item = read(ORIGINAL / name)
    if empty:
        data = item["result"]["data"]
        data["queryMeta"]["coverage"]["returnedRows"] = 0
        data["charts"][0]["series"][0]["points"] = []
    return {
        "tool_name": tool, "arguments": item["arguments"], "used": False,
        "raw": {"isError": item["isError"], "structuredContent": item["result"]},
    }


def paths(*, empty=False):
    return [receipt("mcp-path-frontend.json", HISTORY), receipt("mcp-path-operator.json", HISTORY, empty=empty)]


def dispatch(targets, ident, impact="核对原题指定对象的分钟原值"):
    return chunk(calls=[(ident, "dispatch_business", {
        "question": f"查 {NODE} 作为客户端访问 {' 和 '.join(targets)} 的普通响应时延分钟时序",
        "tools": [HISTORY], "return_mode": "first_result", "decision_impact": impact,
    })])


def worker(receipts, *index):
    return chunk(calls=[(f"history-{i}", HISTORY, receipts[i]["arguments"]) for i in index])


def close(reason, ident="close"):
    return chunk(calls=[(ident, "close_investigation", {"reason": reason})])


def should_synthesize(request, response):
    assert not request["tools"], "成稿轮仍绑定了工具"
    return response


def simulated_timeout(request):
    return should_synthesize(request, TimeoutError("replay generation timeout"))


def scripted_turns(*steps):
    script = iter(steps)

    def respond(request):
        step = next(script)
        return step(request) if callable(step) else step

    return respond


def checked_close_receipt(request):
    tool_messages = [str(message.content) for message in request["messages"] if message.type == "tool"]
    assert any("evidence_incomplete" in text and OPERATOR in text for text in tool_messages)
    return chunk("只查到 frontend 就回答。")


def check_open_followup(request, dispatch_step):
    assert request["tools"], "开放题首条曲线后仍需要正常调查回合"
    public = "\n".join(str(message.content) for message in request["messages"] if message.type in {"human", "tool"})
    assert FRONT in public and OPERATOR in public, "范围查询和首条曲线未回到 Planner"
    return dispatch_step


def open_answer(request):
    material = next(message.content for message in request["messages"]
                    if message.additional_kwargs.get("closeout_material"))
    facts = [line[2:].split(" 原文 ", 1)[0] for line in material.splitlines()
             if line.startswith("- ") and "达到已返回分钟的最高值" in line]
    assert len(facts) == 2, facts
    return should_synthesize(request, chunk(" ".join(facts) + " 原因待验证。"))


def replay(root):
    results = {}
    results["simple"] = replay_case("simple", SIMPLE_GRAPH / "input.json", root / "simple/graph",
                                    simple_script(), baseline=SIMPLE_GRAPH)
    saved = paths()
    results["path"] = replay_case(
        "path", CASES / "path.json", root / "path/graph",
        scripted_turns(
            dispatch([FRONT], "front"), worker(saved, 0), close("第一次就尝试结束", "too-early"),
            checked_close_receipt, dispatch([OPERATOR], "op"), worker(saved, 1),
            lambda request: should_synthesize(request, chunk("两条路径峰值和同刻变化如下。")),
        ),
        sources=saved,
    )
    saved = paths(empty=True)
    results["path-empty"] = replay_case(
        "path-empty", CASES / "path.json", root / "path-empty/graph",
        scripted_turns(
            dispatch([FRONT], "front"), worker(saved, 0), dispatch([OPERATOR], "op"), worker(saved, 1),
            close("operator 分钟查询无有效样本"),
            lambda request: should_synthesize(request, chunk("目前能确认部分结果。")),
        ),
        sources=saved,
    )
    saved = paths()
    results["path-timeout"] = replay_case(
        "path-timeout", CASES / "path.json", root / "path-timeout/graph",
        scripted_turns(
            dispatch([FRONT, OPERATOR], "both"), worker(saved, 0, 1),
            simulated_timeout, simulated_timeout, simulated_timeout,
        ),
        sources=saved,
    )
    saved = paths()
    discovery = receipt("mcp-simple.json", "insights_query_metrics")
    results["open"] = replay_case(
        "open", CASES / "open.json", root / "open/graph",
        scripted_turns(
            chunk(calls=[("discover", "query_business_metrics", {
                "question": "查看该节点访问的路径和已返回时延范围", "object": NODE, "dataset_id": "app-path",
                "metrics": [METRIC, "request_rate"], "limit": 10, "chart_format": "none",
            })]),
            dispatch([FRONT], "front", "核对高峰是尖峰还是持续现象"),
            worker(saved, 0),
            lambda request: check_open_followup(request, dispatch([OPERATOR], "op", "区分单路径尖峰和其他路径持续高位")),
            worker(saved, 1),
            close("两类症状各有分钟来源，未获取原因或反证，当前覆盖足以描述现象"),
            open_answer,
        ),
        sources=[discovery, *saved],
    )
    return results


def score_path(body):
    truth = read(ORIGINAL / "independent-truth.json")["path"]
    body = body.replace(",", "")
    award = {}
    for key, label, shape in (("frontend", FRONT, "短时尖峰"), ("operator", OPERATOR, "持续高位")):
        record = truth[key]
        line = body.split(f"{NODE} → {label} 的普通响应时延", 1)[1].split("（source_", 1)[0]
        award[f"{key}_minute"] = record["peak"] in line
        for position, value in zip(("before", "max", "after"), record["triplet_us"]):
            actual = line.split("分别为 ", 1)[1].split(" µs", 1)[0].split("、")
            index = ("before", "max", "after").index(position)
            award[f"{key}_{position}"] = abs(float(actual[index]) - value) <= 0.5
        award[f"{key}_shape"] = shape in line
    award["same_minute_direction"] = "在 09:01 达峰时" in body and "139096" in body and "下降" in body
    return award


def verify(root, results):
    reports = {key: value["final_report"] for key, value in results.items()}
    counts = {key: report["execution_counts"] for key, report in reports.items()}
    for key in results:
        config = read(root / key / "replay-config.json")
        assert not config["no_match"], (key, config["no_match"])

    simple = counts["simple"]
    assert (simple["direct_queries"], simple["tasks_executed"], simple["planner_model_rounds"]) == (1, 0, 2)
    assert simple["closeout_trigger"] == "evidence" and "后端总数" in reports["simple"]["body"]
    award = score_path(reports["path"]["body"])
    assert all(award.values()), award
    assert counts["path"]["closeout_rounds"] == 1 and counts["path"]["closeout_trigger"] == "evidence"
    events = [json.loads(line) for line in (root / "path/graph/events.jsonl").read_text(encoding="utf-8").splitlines()]
    assert any(item["type"] == "premature_answer" for item in events)
    assert any(item["type"] == "verified_finding" for item in events)

    empty = reports["path-empty"]
    assert empty["answer_status"] == "partial" and "无有效样本" in empty["body"]
    assert "96859.4" in empty["body"].replace(",", "") and counts["path-empty"]["evidence_closeouts"] == 0
    timeout = reports["path-timeout"]
    assert timeout["execution_status"] == "execution_error" and timeout["answer_status"] == "partial"
    assert "成稿请求超时" in timeout["body"] and all(score_path(timeout["body"]).values())

    assert counts["open"]["closeout_trigger"] == "planner" and counts["open"]["evidence_closeouts"] == 0
    assert all(token in reports["open"]["body"] for token in ("短时尖峰", "持续高位", "原因待验证", "source_"))
    summary = {
        "mode": "scripted local model, archived real HTTP payload replay",
        "path_score": f"{sum(award.values())}/{len(award)}", "path_items": award,
        "cases": {name: {
            "execution_status": report["execution_status"], "answer_status": report["answer_status"],
            "stop_reason": report["stop_reason"], "closeout_trigger": counts[name]["closeout_trigger"],
            "closeout_rounds": counts[name]["closeout_rounds"], "report": str(root / name / "graph/report.md"),
        } for name, report in reports.items()},
    }
    (root / "summary.json").write_text(json.dumps(summary, ensure_ascii=False, indent=2), encoding="utf-8")
    print(json.dumps(summary, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=False)
    verify(output, replay(output))
