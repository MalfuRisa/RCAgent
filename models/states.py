"""Inputs and results carried through the two-node investigation graph."""

from typing import TypedDict


class SreParentState(TypedDict, total=False):
    incident_text: str
    task: str
    app_summary: str
    target_namespace: str
    target_cluster: str
    target_resource: str
    query_window: dict
    review_mode: str
    deadline: float
    incident_id: str
    message_id: str
    run_id: str
    output_directory: str

    native_budget: str
    workflow_stage: str
    runtime: str
    conversation_id: str
    workspace_root: str
    execution_status: str
    execution_error: dict | None
    evidence_status: str
    answer_status: str
    final_report: dict
