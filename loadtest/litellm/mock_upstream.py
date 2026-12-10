"""OpenAI-compatible stand-in for LiteLLM to call, matching the gateway's
mock provider: 50-500 ms latency and a fixed 18-in / 92-out token reply
(what the gateway's mock returns for scripts/overshoot.py's prompt)."""
import json
import random
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        time.sleep(random.uniform(0.05, 0.5))
        body = json.dumps({
            "id": "mock", "object": "chat.completion", "created": int(time.time()), "model": "mock-large",
            "choices": [{"index": 0, "finish_reason": "stop",
                         "message": {"role": "assistant", "content": "simulated completion"}}],
            "usage": {"prompt_tokens": 18, "completion_tokens": 92, "total_tokens": 110},
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


ThreadingHTTPServer.daemon_threads = True
ThreadingHTTPServer(("0.0.0.0", 9000), Handler).serve_forever()
