"""Bounded readonly transport policy shared by all investigation inputs."""

NATIVE_READS = frozenset(
    {
        "insights_system_version",
        "insights_list_databases",
        "insights_list_tables",
        "insights_get_tags",
        "insights_meta_metrics",
        "insights_list_cpu_events",
        "insights_k8s_resource",
        "insights_k8s_node_ids",
        "insights_query_metric",
        "insights_describe_query",
        "insights_meta_tag_values",
        "insights_query_list",
        "insights_flow_log_detail",
        "insights_app_log_detail",
    }
)
