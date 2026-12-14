"""LangChain bridge for llm-open-harness.

Exposes POST /v1/complete speaking the harness-neutral message format and
delegates to any chat model LangChain can construct via init_chat_model.

Security:
  * Binds to 127.0.0.1 by default.
  * If BRIDGE_SECRET is set, every request must carry
    "Authorization: Bearer <BRIDGE_SECRET>" (constant-time compare).
    With BRIDGE_REQUIRE_SECRET=1 (set in the container image, which listens
    on all interfaces) the bridge refuses to start without a secret of at
    least 32 characters.
  * BRIDGE_ALLOWED_PROVIDERS (comma separated) restricts which LangChain
    providers callers may select.
  * Provider API keys are read by LangChain integrations from their own
    environment variables; they are never accepted over the wire.

Run:  BRIDGE_SECRET=... uvicorn server:app --host 127.0.0.1 --port 8765
"""
import hmac
import os
from typing import Any, Optional

from fastapi import FastAPI, Header, HTTPException
from pydantic import BaseModel, Field
from langchain.chat_models import init_chat_model
from langchain_core.messages import AIMessage, HumanMessage, SystemMessage, ToolMessage

SECRET = os.environ.get("BRIDGE_SECRET", "")
if os.environ.get("BRIDGE_REQUIRE_SECRET") == "1" and len(SECRET) < 32:
    raise SystemExit("BRIDGE_SECRET must be set to at least 32 characters (e.g. openssl rand -hex 32)")
ALLOWED = {p.strip() for p in os.environ.get("BRIDGE_ALLOWED_PROVIDERS", "").split(",") if p.strip()}

app = FastAPI(title="llm-open-harness langchain bridge", docs_url=None, redoc_url=None)


class Block(BaseModel):
    type: str
    text: Optional[str] = None
    tool_use_id: Optional[str] = None
    tool_name: Optional[str] = None
    tool_input: Optional[Any] = None
    tool_output: Optional[str] = None
    is_error: Optional[bool] = None


class Message(BaseModel):
    role: str
    content: list[Block]


class Tool(BaseModel):
    name: str
    description: str
    input_schema: dict


class CompleteRequest(BaseModel):
    model: str = Field(max_length=200)
    model_provider: Optional[str] = Field(default=None, max_length=100)
    system: Optional[str] = None
    messages: list[Message]
    tools: list[Tool] = []
    max_tokens: Optional[int] = None
    temperature: Optional[float] = None


@app.get("/healthz")
def healthz():
    return {"status": "ok"}


def _auth(authorization: Optional[str]) -> None:
    if not SECRET:
        return
    expected = "Bearer " + SECRET
    if not authorization or not hmac.compare_digest(authorization.encode(), expected.encode()):
        raise HTTPException(status_code=401, detail="unauthorized")


def _to_lc(req: CompleteRequest) -> list:
    out: list = []
    if req.system:
        out.append(SystemMessage(content=req.system))
    for m in req.messages:
        if m.role == "assistant":
            text = "".join(b.text or "" for b in m.content if b.type == "text")
            calls = [
                {"id": b.tool_use_id, "name": b.tool_name, "args": b.tool_input or {}}
                for b in m.content if b.type == "tool_use"
            ]
            out.append(AIMessage(content=text, tool_calls=calls))
        else:
            text = []
            for b in m.content:
                if b.type == "tool_result":
                    out.append(ToolMessage(content=b.tool_output or "", tool_call_id=b.tool_use_id or "",
                                           status="error" if b.is_error else "success"))
                elif b.type == "text" and b.text:
                    text.append(b.text)
            if text:
                out.append(HumanMessage(content="".join(text)))
    return out


@app.post("/v1/complete")
def complete(req: CompleteRequest, authorization: Optional[str] = Header(default=None)):
    _auth(authorization)
    if ALLOWED and (req.model_provider or "") not in ALLOWED:
        raise HTTPException(status_code=403, detail="model provider not allowed")
    kwargs: dict[str, Any] = {}
    if req.max_tokens:
        kwargs["max_tokens"] = req.max_tokens
    if req.temperature is not None:
        kwargs["temperature"] = req.temperature
    try:
        model = init_chat_model(req.model, model_provider=req.model_provider, **kwargs)
        if req.tools:
            model = model.bind_tools([
                {"type": "function", "function": {"name": t.name, "description": t.description, "parameters": t.input_schema}}
                for t in req.tools
            ])
        ai: AIMessage = model.invoke(_to_lc(req))
    except Exception as e:  # surface as retryable upstream failure, without echoing secrets
        raise HTTPException(status_code=502, detail=f"upstream model error: {type(e).__name__}")

    content: list[dict] = []
    text = ai.content if isinstance(ai.content, str) else "".join(
        p.get("text", "") for p in ai.content if isinstance(p, dict) and p.get("type") == "text")
    if text:
        content.append({"type": "text", "text": text})
    for i, tc in enumerate(ai.tool_calls or []):
        content.append({"type": "tool_use", "tool_use_id": tc.get("id") or f"lc_{i}",
                        "tool_name": tc["name"], "tool_input": tc.get("args") or {}})
    usage = ai.usage_metadata or {}
    return {
        "message": {"role": "assistant", "content": content},
        "stop_reason": "tool_use" if ai.tool_calls else "end_turn",
        "usage": {"input_tokens": usage.get("input_tokens", 0), "output_tokens": usage.get("output_tokens", 0)},
    }
