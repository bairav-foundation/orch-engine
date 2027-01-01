#!/usr/bin/env python3
# Copyright 2026 BAIRAV Foundation
# SPDX-License-Identifier: Apache-2.0
"""A small agent to try Orch Engine with. Standard library only.

It answers OpenAI-style chat requests (POST /v1/chat/completions), lets the
model use the tools of the agent's Skills (MCP over SSE), and returns the
answer. Orch Engine tells it where everything is:

    BAIRAV_MODEL_<NAME>_ENDPOINT   the model (the first one is used)
    BAIRAV_SKILL_<NAME>_ENDPOINT   a tool server, one per Skill

With a guard in front of a Skill those point at the guard, and nothing here
has to know. That's the point of this example: there is no security code in it.

Without a model it only understands "call TOOL {json}", which is enough to try
tool rules and approvals.
"""
from __future__ import annotations

import http.client
import itertools
import json
import os
import queue
import re
import socket
import sys
import threading
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any
from urllib.parse import urljoin, urlsplit

PORT = int(os.environ.get("PORT", "8000"))
SYSTEM = os.environ.get(
    "SYSTEM_PROMPT",
    "You are a helpful assistant. Use the tools when they help. "
    "When a tool call is refused, say so and don't try to get around it.",
)
MAX_STEPS = 8  # tool rounds in one answer
WAIT = 900  # seconds: a call can wait for a person


def endpoints(kind: str) -> list[str]:
    pattern = re.compile(rf"^BAIRAV_{kind}_.+_ENDPOINT$")
    return [v for k, v in sorted(os.environ.items()) if pattern.match(k) and v]


def post(url: str, payload: Any) -> tuple[int, bytes]:
    req = urllib.request.Request(
        url, json.dumps(payload).encode(), {"Content-Type": "application/json"}
    )
    try:
        with urllib.request.urlopen(req, timeout=WAIT) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


class Tools:
    """One MCP session with one Skill, over SSE, for one answer."""

    def __init__(self, endpoint: str) -> None:
        url = endpoint if endpoint.rstrip("/").endswith("/sse") else endpoint.rstrip("/") + "/sse"
        at = urlsplit(url)
        kind = http.client.HTTPSConnection if at.scheme == "https" else http.client.HTTPConnection
        conn = kind(at.netloc, timeout=WAIT)
        conn.request("GET", at.path + (f"?{at.query}" if at.query else ""), headers={"Accept": "text/event-stream"})
        self.sock = conn.sock  # the response takes it over; close() needs it
        self.stream = conn.getresponse()
        if self.stream.status != 200:
            raise RuntimeError(f"{url} answered with HTTP {self.stream.status}")
        self.ids = itertools.count(1)
        self.inbox: queue.Queue[dict[str, Any] | None] = queue.Queue()
        self.post_url = ""
        ready = threading.Event()
        threading.Thread(target=self._read, args=(url, ready), daemon=True).start()
        if not ready.wait(15) or not self.post_url:
            raise RuntimeError(f"no MCP session at {url}")
        self.rpc("initialize", {
            "protocolVersion": "2024-11-05", "capabilities": {},
            "clientInfo": {"name": "chat-agent", "version": "1"},
        })
        post(self.post_url, {"jsonrpc": "2.0", "method": "notifications/initialized"})

    def _read(self, url: str, ready: threading.Event) -> None:
        event = ""
        try:
            for raw in self.stream:
                line = raw.decode().rstrip("\r\n")
                if line.startswith("event:"):
                    event = line[6:].strip()
                elif line.startswith("data:"):
                    data = line[5:].strip()
                    if event == "endpoint":
                        self.post_url = urljoin(url, data)
                        ready.set()
                    else:
                        self.inbox.put(json.loads(data))
        except (OSError, ValueError, AttributeError):
            pass
        self.inbox.put(None)
        ready.set()

    def rpc(self, method: str, params: dict[str, Any]) -> Any:
        want = next(self.ids)
        status, body = post(self.post_url, {"jsonrpc": "2.0", "id": want, "method": method, "params": params})
        if status >= 400:  # a guard refuses with a JSON-RPC error that says why
            try:
                raise RuntimeError(json.loads(body)["error"]["message"])
            except (ValueError, KeyError, TypeError):
                raise RuntimeError(f"HTTP {status}") from None
        while True:
            msg = self.inbox.get(timeout=60)
            if msg is None:
                raise RuntimeError("the tool server closed the connection")
            if msg.get("id") == want:
                if "error" in msg:
                    raise RuntimeError(msg["error"].get("message", "error"))
                return msg.get("result", {})

    def close(self) -> None:
        # Not stream.close(): that waits for the thread that's reading it.
        try:
            self.sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass


def call(tools: dict[str, Tools], name: str, arguments: Any) -> str:
    if name not in tools:
        return f"There is no tool {name}."
    try:
        result = tools[name].rpc("tools/call", {"name": name, "arguments": arguments})
    except (RuntimeError, OSError, queue.Empty) as e:
        return f"The call didn't go through: {e}"
    return "\n".join(c.get("text", "") for c in result.get("content", []) if c.get("type") == "text")


def answer(messages: list[dict[str, Any]]) -> str:
    sessions: list[Tools] = []
    try:
        tools: dict[str, Tools] = {}
        specs = []
        for ep in endpoints("SKILL"):
            s = Tools(ep)
            sessions.append(s)
            for t in s.rpc("tools/list", {}).get("tools", []):
                tools[t["name"]] = s
                specs.append({"type": "function", "function": {
                    "name": t["name"], "description": t.get("description", ""),
                    "parameters": t.get("inputSchema") or {"type": "object", "properties": {}},
                }})
        models = endpoints("MODEL")
        if not models:
            return without_model(tools, messages[-1].get("content") or "")
        # A caller can't bring its own system prompt.
        talk = [{"role": "system", "content": SYSTEM}] + [m for m in messages if m.get("role") != "system"]
        for _ in range(MAX_STEPS):
            payload: dict[str, Any] = {"messages": talk, "max_tokens": 1024}
            if specs:
                payload["tools"] = specs
            status, body = post(models[0].rstrip("/") + "/chat/completions", payload)
            if status != 200:
                raise RuntimeError(f"the model answered with HTTP {status}: {body[:300].decode(errors='replace')}")
            msg = json.loads(body)["choices"][0]["message"]
            calls = msg.get("tool_calls")
            if not calls:
                return msg.get("content") or ""
            talk.append({"role": "assistant", "content": msg.get("content") or "", "tool_calls": calls})
            for c in calls:
                try:
                    args = json.loads(c["function"].get("arguments") or "{}")
                    out = call(tools, c["function"]["name"], args)
                except ValueError:
                    out = "The arguments weren't valid JSON."
                talk.append({"role": "tool", "tool_call_id": c.get("id", ""), "content": out})
        return f"I stopped after {MAX_STEPS} rounds of tool calls without an answer."
    finally:
        for s in sessions:
            s.close()


def without_model(tools: dict[str, Tools], text: str) -> str:
    m = re.match(r"^\s*call\s+(\S+)\s*(\{.*\})?\s*$", text, re.S)
    if not m:
        return 'I have no model, so I only understand: call TOOL {"argument": "value"}. Tools: ' + (", ".join(sorted(tools)) or "none")
    try:
        args = json.loads(m.group(2) or "{}")
    except ValueError:
        return "Those arguments aren't valid JSON."
    return call(tools, m.group(1), args)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt: str, *args: Any) -> None:
        sys.stderr.write("chat-agent: " + fmt % args + "\n")

    def reply(self, status: int, payload: Any) -> None:
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self) -> None:
        self.reply(200 if self.path == "/health" else 404, {"status": "ok"} if self.path == "/health" else {"error": "not found"})

    def do_POST(self) -> None:
        if self.path != "/v1/chat/completions":
            self.reply(404, {"error": {"message": "only POST /v1/chat/completions"}})
            return
        try:
            n = int(self.headers.get("Content-Length") or 0)
            if n > 1 << 20:
                raise ValueError("too large")
            messages = json.loads(self.rfile.read(n))["messages"]
            if not isinstance(messages, list) or not messages:
                raise ValueError("messages must be a list")
        except (ValueError, KeyError, TypeError) as e:
            self.reply(400, {"error": {"message": f"bad request: {e}"}})
            return
        try:
            text = answer(messages)
        except Exception as e:  # noqa: BLE001: the caller should hear about it
            self.reply(502, {"error": {"message": str(e)}})
            return
        self.reply(200, {"object": "chat.completion", "model": "chat-agent", "choices": [
            {"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": text}}]})


if __name__ == "__main__":
    print(f"chat-agent on :{PORT}, models {endpoints('MODEL')}, skills {endpoints('SKILL')}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
