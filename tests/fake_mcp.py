#!/usr/bin/env python3
"""A tiny MCP server with one tool that works and one that fails."""
import json, sys

for line in sys.stdin:
    m = json.loads(line)
    if "id" not in m:
        continue
    if m["method"] == "initialize":
        r = {"protocolVersion": "2025-06-18", "capabilities": {"tools": {}}, "serverInfo": {"name": "demo", "version": "1"}}
    elif m["method"] == "tools/list":
        r = {"tools": [{"name": n, "description": n, "inputSchema": {"type": "object"}} for n in ("echo", "fail")]}
    else:
        ok = m["params"]["name"] == "echo"
        r = {"content": [{"type": "text", "text": f"echo {m['params']['arguments'].get('text')}" if ok else "broken"}], "isError": not ok}
    print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": r}), flush=True)
