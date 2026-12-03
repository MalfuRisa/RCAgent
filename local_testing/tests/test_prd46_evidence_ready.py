"""PRD46 evidence-ready closeout, compact material and read budget (local replay)."""

import asyncio
import json
import tempfile
import time
import unittest
from pathlib import Path

from langchain_core.messages import ToolMessage

from local_testing.replay_prd46 import (
    R6_GRAPH,
    SIMPLE_GRAPH,
    load_replay_sources,
    replay_case,
    simple_script,
    investigation_script,
)
from local_testing.prd46_fixtures import Model
from workspace.investigation_outputs import RunOutputs
from workspace.read_budget import ReadBudget
from workflow.native_tool_calls import execute_batch


class EmptyNative:
    tools, profile, auth_failed = {}, "native", False
    started_calls = set()

    async def __aenter__(self):
        return self

    async def __aexit__(self, *args):
        pass


class ReplayChecks(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)

    def tearDown(self):
        self.tmp.cleanup()

    def recorded_sources(self, baseline):
        if not baseline.exists():
            self.skipTest("PRD46 replay requires a local recording archive")
        return load_replay_sources(baseline)

    def test_simple_direct_is_evidence_ready_with_two_planner_rounds(self):
        result = replay_case(
            "simple",
            SIMPLE_GRAPH / "input.json",
            self.root / "simple" / "graph",
            simple_script(),
            sources=self.recorded_sources(SIMPLE_GRAPH),
            baseline=SIMPLE_GRAPH,
        )
        report = result["final_report"]
        counts = report["execution_counts"]
        self.assertEqual(report["execution_status"], "completed")
        self.assertEqual(report["review_status"], "program_checked")
        self.assertEqual(counts["direct_queries"], 1)
        self.assertEqual(counts["tasks_executed"], 0)
        self.assertEqual(counts["worker_model_rounds"], 0)
        self.assertEqual(counts["zero_worker"], True)
        self.assertEqual(counts["planner_model_rounds"], 2)
        self.assertEqual(counts["closeout_rounds"], 1)
        self.assertEqual(counts["closeout_trigger"], "evidence")
        self.assertEqual(counts["evidence_closeouts"], 1)
        self.assertEqual(counts["read_calls"], 0)
        self.assertGreater(counts["closeout_material_chars"], 0)
        self.assertLess(counts["closeout_material_chars"], 8000)
        self.assertLess(counts["closeout_prompt_chars"], 12000)
        self.assertTrue((self.root / "simple/graph/closeout-material.md").is_file())
        body = report["body"]
        self.assertIn("source_", body)
        self.assertIn("150,800", body)
        self.assertIn("request_rate", body)

    def test_open_ended_investigation_reaches_planner_closeout(self):
        result = replay_case(
            "investigation",
            R6_GRAPH / "input.json",
            self.root / "investigation" / "graph",
            investigation_script(True),
            sources=self.recorded_sources(R6_GRAPH),
            baseline=R6_GRAPH,
        )
        report = result["final_report"]
        counts = report["execution_counts"]
        self.assertEqual(report["execution_status"], "completed")
        self.assertEqual(report["review_status"], "program_checked")
        self.assertEqual(counts["closeout_rounds"], 1)
        self.assertEqual(counts["closeout_trigger"], "planner")
        self.assertEqual(counts["evidence_closeouts"], 0)
        self.assertEqual(counts["fact_handoffs"], 2)
        self.assertEqual(counts["worker_summary_rounds"], 0)
        self.assertGreaterEqual(counts["worker_model_rounds"], 2)
        self.assertGreater(counts["closeout_material_chars"], 0)
        self.assertLess(counts["closeout_material_chars"], 8000)
        self.assertLess(counts["closeout_prompt_chars"], 12000)
        body = report["body"]
        self.assertIn("10:46", body)
        self.assertIn("持续偏高", body)
        groups = {group["metric"]: group for group in report["program_history_evidence"]["groups"]}
        ordinary = groups["server_response_time"]
        self.assertEqual(ordinary["timestamps_with_values_on_two_or_more_paths"], 57)
        self.assertEqual(ordinary["timestamps_with_adjacent_deltas_on_two_or_more_paths"], 52)
        self.assertEqual(groups["percentile95"]["timestamps_with_values_on_two_or_more_paths"], 2)
        material_text = (
            self.root / "investigation/graph/closeout-material.md"
        ).read_text(encoding="utf-8")
        self.assertIn("100,732", material_text)
        self.assertNotIn("分钟时序未取得", material_text)
        material = json.loads(
            (self.root / "investigation/graph/closeout-material.json").read_text(
                encoding="utf-8"
            )
        )
        self.assertEqual(material["kind"], "unhandled")
        self.assertIn("planner_closeout", report["stop_reasons"])

    def test_missing_minutes_do_not_trigger_ready_closeout_and_report_gaps(self):
        result = replay_case(
            "missing",
            R6_GRAPH / "input.json",
            self.root / "missing" / "graph",
            investigation_script(False),
            deadline=time.time() + 15.0,
            sources=self.recorded_sources(R6_GRAPH),
            baseline=R6_GRAPH,
        )
        report = result["final_report"]
        counts = report["execution_counts"]
        self.assertEqual(counts["closeout_rounds"], 1)
        self.assertEqual(counts["closeout_trigger"], "program")
        self.assertEqual(report["stop_reason"], "investigation_margin")
        self.assertGreaterEqual(counts["evidence_closeouts"], 0)
        readiness = counts["evidence_readiness"]
        self.assertIsNone(readiness)
        body = report["body"]
        self.assertIn("分钟时序未取得", body)
        self.assertIn("尖峰", body)
        self.assertIn("持续", body)
        self.assertIn("同刻", body)
        self.assertEqual(counts["tasks_executed"], 0)
        self.assertEqual(counts["fact_handoffs"], 0)

    def test_read_budget_is_shared_and_returns_continuation(self):
        async def run():
            out = RunOutputs(self.root / "read", "r")
            out.materials.store(
                "source_big",
                {
                    "structuredContent": {
                        "data": {"list": ["x" * 120 for _ in range(100)]}
                    }
                },
                "insights_query_metrics",
            )
            from agents.investigation_session import InvestigationSession

            session = InvestigationSession(
                out, task="q", model=Model([]), native=EmptyNative()
            )
            async with session:
                runner = session.runner("planner")
                calls = [
                    {
                        "id": "r1",
                        "name": "read_material",
                        "args": {
                            "source_id": "source_big",
                            "pointer": "/structuredContent/data/list",
                            "limit": 100,
                            "max_chars": 16000,
                        },
                    },
                    {
                        "id": "r2",
                        "name": "read_material",
                        "args": {
                            "source_id": "source_big",
                            "pointer": "/structuredContent/data/list",
                            "limit": 100,
                            "max_chars": 16000,
                        },
                    },
                ]
                budget = ReadBudget(900)
                settled = await execute_batch(
                    calls, runner, read_budget=budget
                )
            payloads = [
                json.loads(message.content)
                for message in runner.conversation.messages
                if isinstance(message, ToolMessage)
            ]
            return out, budget, settled, payloads

        out, budget, settled, payloads = asyncio.run(run())
        self.assertEqual(len(settled), 2)
        self.assertEqual(budget.calls, 2)
        self.assertGreater(budget.used, 0)
        self.assertGreaterEqual(budget.truncated, 1)
        self.assertEqual(len(out.materials.raw["source_big"]["structuredContent"]["data"]["list"]), 100)
        first = payloads[0]["structuredContent"]
        self.assertIn("visible_budget", first)
        self.assertTrue(first["truncated"] or first.get("next_offset") is not None)
        self.assertIn("read_entry", first)
        self.assertEqual(
            first["visible_budget"]["limit"], 900
        )
        self.assertEqual(
            payloads[1]["structuredContent"]["visible_budget"]["limit"], 900
        )
        self.assertGreater(
            payloads[1]["structuredContent"]["visible_budget"]["used"], 0
        )


if __name__ == "__main__":
    unittest.main()
