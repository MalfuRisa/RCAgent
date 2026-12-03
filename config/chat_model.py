"""Streaming client for the OpenAI-compatible model endpoint."""

import httpx
from langchain_openai import ChatOpenAI

from . import settings


def get_investigation_model():
    return ChatOpenAI(
        model=settings.LLM_MODEL,
        api_key=settings.LLM_API_KEY,
        base_url=settings.LLM_BASE_URL or None,
        max_retries=0,
        timeout=httpx.Timeout(
            settings.INVESTIGATION_IDLE_TIMEOUT,
            connect=settings.INVESTIGATION_CONNECT_TIMEOUT,
        ),
        stream_usage=True,
    )
