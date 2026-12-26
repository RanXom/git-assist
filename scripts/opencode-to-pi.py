#!/usr/bin/env python3
"""Convert an `opencode session export` JSON into a pi (pi-coding-agent) session JSONL.

Keeps only conversational text turns (user messages + assistant text answers);
tool calls, tool results, reasoning and system injections are dropped.
"""
import datetime
import json
import os
import random
import shutil
import sys
import uuid

EXPORT = sys.argv[1] if len(sys.argv) > 1 else "/tmp/opencode/oc-export.json"
CWD = sys.argv[2] if len(sys.argv) > 2 else "/home/ranxom/dev/Projects/git-assist"

MAX_USER_CHARS = int(os.environ.get("MAX_USER_CHARS", "40000"))
MAX_ASSISTANT_CHARS = int(os.environ.get("MAX_ASSISTANT_CHARS", "40000"))


def text_of(m):
    t = m.get("type")
    if t == "user":
        return (m.get("text") or "").strip()
    if t == "assistant":
        parts = m.get("content") or []
        if isinstance(parts, list):
            out = []
            for p in parts:
                if isinstance(p, dict) and p.get("type") == "text":
                    s = (p.get("text") or "").strip()
                    if s:
                        out.append(s)
            return "\n\n".join(out)
    return ""


def iso_from_ms(ms):
    dt = datetime.datetime.fromtimestamp(ms / 1000.0, tz=datetime.timezone.utc)
    return dt.strftime("%Y-%m-%dT%H:%M:%S.") + f"{dt.microsecond // 1000:03d}Z"


def main():
    data = json.load(open(EXPORT, encoding="utf-8"))
    msgs = data["messages"]

    turns = []
    for m in msgs:
        t = m.get("type")
        if t == "user":
            tx = text_of(m)
            if tx:
                turns.append(("user", tx, m.get("time", {}).get("created")))
        elif t == "assistant":
            tx = text_of(m)
            if tx:
                tm = m.get("time", {})
                turns.append(("assistant", tx, tm.get("completed") or tm.get("created")))

    now = datetime.datetime.now(datetime.timezone.utc)
    now_ms = int(now.timestamp() * 1000)
    session_id = str(uuid.uuid4())
    used_ids = set()

    def short_id():
        while True:
            s = f"{random.randrange(16 ** 8):08x}"
            if s not in used_ids:
                used_ids.add(s)
                return s

    lines = [json.dumps({
        "type": "session",
        "version": 3,
        "id": session_id,
        "timestamp": iso_from_ms(now_ms),
        "cwd": CWD,
    }, ensure_ascii=False)]

    prev_id = None
    last_ms = None
    for role, text, ms in turns:
        limit = MAX_USER_CHARS if role == "user" else MAX_ASSISTANT_CHARS
        if len(text) > limit:
            text = text[:limit] + f"\n\n[... message truncated at {limit} chars for the pi session import; full text is in the original OpenCode session ...]"
        if not isinstance(ms, int):
            ms = (last_ms or now_ms - 3600_000) + 30_000
        if last_ms is not None and ms <= last_ms:
            ms = last_ms + 1000
        last_ms = ms
        eid = short_id()
        if role == "user":
            msg = {"role": "user", "content": [{"type": "text", "text": text}], "timestamp": ms}
        else:
            msg = {
                "role": "assistant",
                "content": [{"type": "text", "text": text}],
                "api": "openai-completions",
                "provider": "opencode-go",
                "model": "deepseek-v4.1-flash",
                "usage": {
                    "input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0,
                    "reasoning": 0, "totalTokens": 0,
                    "cost": {"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0, "total": 0, "totalFromProvider": False},
                },
                "stopReason": "stop",
                "timestamp": ms,
                "durationMs": 0,
            }
        lines.append(json.dumps({
            "type": "message",
            "id": eid,
            "parentId": prev_id,
            "timestamp": iso_from_ms(ms),
            "message": msg,
        }, ensure_ascii=False))
        prev_id = eid

    slug = "--" + CWD.strip("/").replace("/", "-") + "--"
    out_dir = os.path.expanduser(os.path.join("~/.pi/agent/sessions", slug))
    os.makedirs(out_dir, exist_ok=True)
    stamp = now.strftime("%Y-%m-%dT%H-%M-%S-") + f"{now.microsecond // 1000:03d}Z"
    out_path = os.path.join(out_dir, f"{stamp}_{session_id}.jsonl")
    with open(out_path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines) + "\n")
    shutil.copyfile(out_path, "/tmp/opencode/pi-session-copy.jsonl")
    print(f"wrote {out_path}")
    print(f"lines={len(lines)} turns={len(turns)} bytes={os.path.getsize(out_path)}")


if __name__ == "__main__":
    main()
