#!/usr/bin/env python3
"""A tiny MCP server with demo mode and a scripted REA hot/cold mode."""
import json, os, sys, time

rea_mode = os.environ.get("FAKE_MCP_MODE") == "rea"
loaded = False


def tool_def(name):
    return {"name": name, "description": f"{name}\nextra detail", "inputSchema": {"type": "object"}}


for line in sys.stdin:
    m = json.loads(line)
    if "id" not in m:
        continue
    if rea_mode:
        if m["method"] == "initialize":
            r = {
                "protocolVersion": "2025-06-18",
                "capabilities": {"tools": {"listChanged": True}},
                "serverInfo": {"name": "rea", "version": "7.1.0"},
                "instructions": "REA test server ready",
            }
        elif m["method"] == "tools/list":
            cursor = (m.get("params") or {}).get("cursor")
            if not cursor:
                r = {"tools": [tool_def("discover_tools")], "nextCursor": "page2"}
            else:
                names = ["binary_session", "inspect_artifact", "slow_op"] if loaded else ["binary_session"]
                r = {"tools": [tool_def(n) for n in names]}
        else:
            name = m["params"]["name"]
            args = m["params"].get("arguments") or {}
            if name == "discover_tools":
                loaded = True
                print(json.dumps({"jsonrpc": "2.0", "method": "notifications/tools/list_changed"}), flush=True)
                follow = json.dumps([{"name": "rea__inspect_artifact", "args": {"path": "/bin/true"}}])
                r = {"content": [{"type": "text", "text": f"NEXT_TOOL {follow}"}], "isError": False}
            elif name == "inspect_artifact":
                r = {"content": [], "structuredContent": {"artifact": args.get("path"), "format": "ELF"}, "isError": False}
            elif name == "slow_op":
                time.sleep(2)
                r = {"content": [{"type": "text", "text": "slow ok"}], "isError": False}
            else:
                r = {"content": [{"type": "text", "text": "session ok"}], "isError": False}
    else:
        if m["method"] == "initialize":
            r = {"protocolVersion": "2025-06-18", "capabilities": {"tools": {}}, "serverInfo": {"name": "demo", "version": "1"}}
        elif m["method"] == "tools/list":
            r = {"tools": [{"name": n, "description": n, "inputSchema": {"type": "object"}} for n in ("echo", "fail")]}
        else:
            ok = m["params"]["name"] == "echo"
            r = {"content": [{"type": "text", "text": f"echo {m['params']['arguments'].get('text')}" if ok else "broken"}], "isError": not ok}
    print(json.dumps({"jsonrpc": "2.0", "id": m["id"], "result": r}), flush=True)
