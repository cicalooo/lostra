#!/usr/bin/env python3
"""A scripted stand-in for ninfer-serve. No model: replies depend only on words in the request."""
import json, os, re, sys, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

arg = lambda name: sys.argv[sys.argv.index(name) + 1]
KEY = open(arg("--config")).read().split("=", 1)[1].strip()
CTX = int(arg("--max-context"))
HERE = os.path.dirname(sys.argv[1])
tokens = lambda text: len(text) // 4 + 1


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a): pass

    def reply(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        self.reply(200, {"status": "ok"})

    def event(self, body):
        self.wfile.write(f"data: {json.dumps(body)}\n\n".encode())
        self.wfile.flush()

    def delta(self, **d):
        self.event({"choices": [{"index": 0, "delta": d}]})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.headers.get("Authorization") != f"Bearer {KEY}":
            return self.reply(401, {"error": {"message": "bad key"}})
        if self.path == "/tokenize":
            return self.reply(200, {"tokens": [0] * tokens(body["content"])})
        prompt = json.dumps(body["messages"])
        with open(os.path.join(HERE, "requests.jsonl"), "a") as f:
            f.write(json.dumps(body) + "\n")
        if tokens(prompt) + body["max_tokens"] > CTX:
            return self.reply(400, {"error": {"message": f"context overflow {tokens(prompt)}+{body['max_tokens']}"}})
        last = body["messages"][-1]
        ask = last["content"] if isinstance(last["content"], str) else json.dumps(last["content"])
        crash = os.path.join(HERE, "crashed")
        if "CRASH" in ask and not os.path.exists(crash):
            open(crash, "w").close()
            os._exit(3)
        self.send_response(200)
        self.end_headers()
        self.event({"choices": [], "prompt_progress": {"total": 10, "cache": 0, "processed": 5, "time_ms": 1}})
        finish = "stop"
        facts = " ".join(dict.fromkeys(re.findall(r"FACT-\w+", prompt)))
        if "You compress" in prompt:
            out = f"## Facts\n{facts}"
        elif "Write a title" in ask:
            out = "Test title"
        elif "RECALL" in ask:
            out = f"I know {facts}"
        elif last["role"] == "user" and "TOOL " in ask:
            for i, call in enumerate(json.loads(ask.split("TOOL ", 1)[1])):
                self.delta(tool_calls=[{"index": i, "id": f"c{i}", "function": {"name": call["name"], "arguments": ""}}])
                self.delta(tool_calls=[{"index": i, "function": {"arguments": json.dumps(call["args"])}}])
            out, finish = "", "tool_calls"
        elif last["role"] == "tool" and "NEXT_TOOL " in ask:
            advertised = {t["function"]["name"] for t in body.get("tools", [])}
            calls = json.loads(ask.split("NEXT_TOOL ", 1)[1])
            missing = [c["name"] for c in calls if c["name"] not in advertised]
            if missing:
                out = f"MISSING_TOOLS {missing}"
            else:
                for i, call in enumerate(calls):
                    self.delta(tool_calls=[{"index": i, "id": f"n{i}", "function": {"name": call["name"], "arguments": ""}}])
                    self.delta(tool_calls=[{"index": i, "function": {"arguments": json.dumps(call["args"])}}])
                out, finish = "", "tool_calls"
        elif "SLOW" in ask:
            for _ in range(400):
                self.delta(content="tick ")
                time.sleep(0.05)
            out = ""
        elif "PONDER" in ask:
            for i in range(60):
                self.delta(reasoning_content=f"step {i} of thinking about it\n")
                time.sleep(0.05)
            out = "A considered answer with **bold** words."
        else:
            self.delta(reasoning_content="thinking")
            out = f"echo: {ask[:200]}"
        for word in re.findall(r"\S+\s*", out):
            self.delta(content=word)
        self.event({"choices": [{"index": 0, "delta": {}, "finish_reason": finish}],
                    "timings": {"predicted_n": tokens(out), "predicted_ms": 250.0, "predicted_per_second": 48.5, "draft_n": 20, "draft_n_accepted": 15}})
        self.event({"choices": [], "usage": {"prompt_tokens": tokens(prompt), "completion_tokens": tokens(out)}})
        self.wfile.write(b"data: [DONE]\n\n")


if os.path.exists(os.path.join(HERE, "slowstart")):
    time.sleep(60)
ThreadingHTTPServer(("127.0.0.1", int(arg("--port"))), Handler).serve_forever()
