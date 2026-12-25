"""Scripted conversations with a pretend provider. No external services or credentials."""

import hashlib
import json
import os
import pathlib
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

binary = pathlib.Path(
    os.getenv("MEAT_BINARY", pathlib.Path(__file__).resolve().parents[1] / "bin/meat")
).resolve()
diff = "diff --git a/a.py b/a.py\n@@ -1,25 +1,25 @@\n" + "-old_call()\n" * 25
diff += "+new_call()\n" * 25
keep = {"remove": [], "replace": [], "fold": []}
folds = [{"start_line": 3, "end_line": 27}, {"start_line": 28, "end_line": 52}]
short = dict(keep, fold=folds, summary="Short")
thought = {"type": "reasoning", "id": "r1", "encrypted_content": "opaque <&> é"}


class Script(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.seen.append(body)
        step = self.server.steps.pop(0)
        anth = self.path.endswith("/messages")
        self.send_response(step if isinstance(step, int) else 200)
        self.end_headers()
        if isinstance(step, int):
            return
        name, value = step
        usage = {"input_tokens": 100, "output_tokens": 10}
        if name == "error":
            reply = {"type": "error", "status": "failed", "error": {"message": value}}
            self.wfile.write(json.dumps(reply).encode())
            return
        if name == "text":
            block = {"type": "text", "text": value}
            item = {"type": "message", "role": "assistant"}
            item["content"] = [{"type": "output_text", "text": value}]
        else:
            block = {"type": "tool_use", "id": "t", "name": name, "input": value}
            item = {"type": "function_call", "call_id": "t", "name": name}
            item["arguments"] = json.dumps(value)
        if anth:
            reply = {"content": [block], "stop_reason": "tool_use", "usage": usage}
        else:
            reply = {"status": "completed", "output": [thought, item], "usage": usage}
        self.wfile.write(json.dumps(reply).encode())


def talk(steps, model="gpt-test", repo=False):
    """Runs one review against the scripted steps, returning the process and the requests."""
    with (
        tempfile.TemporaryDirectory() as wd,
        HTTPServer(("127.0.0.1", 0), Script) as server,
    ):
        if repo:
            subprocess.run(["git", "init", "-q"], cwd=wd, check=True)
        server.steps, server.seen = list(steps), []
        threading.Thread(target=server.serve_forever, daemon=True).start()
        url = f"http://127.0.0.1:{server.server_port}"
        env = dict(os.environ, MEAT_CACHE="")
        for name in ["OPENAI", "ANTHROPIC"]:
            env |= {f"{name}_API_KEY": "demo", f"{name}_BASE_URL": url}
        done = subprocess.run(
            [binary, "-json", "-model", model],
            cwd=wd,
            env=env,
            input=diff,
            text=True,
            capture_output=True,
            check=False,
            timeout=20,
        )
        server.shutdown()
        assert not server.steps, (server.steps, done.stderr)
        return done, server.seen


draft = ("submit", dict(keep, summary="Long"))
for model in ["gpt-test", "claude-test"]:
    # A draft that keeps nearly everything gets another try, which may preview first.
    done, seen = talk([draft, ("preview_plan", keep), ("submit", short)], model)
    result = json.loads(done.stdout)
    assert result["summary"] == "Short" and result["smart_diff"].count("...") == 2
    assert result["input_tokens"] == 300 and result["output_tokens"] == 30
    assert "Pressure: high retention" in json.dumps(seen[1])
    # If that try fails, the draft stands.
    done, _ = talk([draft, 401], model)
    assert json.loads(done.stdout)["smart_diff"] == diff
    # Prose without a tool call gets a reminder, not an error.
    done, seen = talk([("text", "Hm."), ("submit", short)], model)
    assert json.loads(done.stdout)["summary"] == "Short"
    last = seen[1]["messages" if model[0] == "c" else "input"][-1]
    assert last["role"] == "user" and "Call preview_plan or submit" in json.dumps(last)
    # A provider's own words are shown, but not a key it quotes.
    done, _ = talk([("error", "refused key demo")], model)
    assert done.returncode == 1 and "refused key [key]" in done.stderr, done.stderr
print("Refinement, draft and reminder OK")

_, seen = talk([draft, ("submit", short)])
assert seen[1]["input"][1] == thought and seen[1]["input"][2]["call_id"] == "t"
print("Reasoning replayed OK")

# What the model is told decides how well it reads, so a change here has to be
# deliberate. These are the first requests of the Go version at 6b86ca7, but for
# the order of the tools and OpenAI's strict flag, which Blood turns off.
pins = {
    ("gpt-test", False): "42894c4ac157a5d1",
    ("gpt-test", True): "52be85796e1b95d8",
    ("claude-test", False): "1f3b5b5dcd628788",
    ("claude-test", True): "6a02e0e76aba5c17",
}
for (model, repo), pin in pins.items():
    body = talk([("submit", short)], model, repo)[1][0]
    first = body["messages" if model[0] == "c" else "input"][0]["content"]
    text = first if isinstance(first, str) else first[0]["text"]
    settings = {k: v for k, v in body.items() if k not in ("messages", "input")}
    settings["tools"].sort(key=lambda tool: tool["name"])
    for tool in settings["tools"]:
        tool.pop("strict", None)
    data = json.dumps([text, settings], sort_keys=True, ensure_ascii=False)
    got = hashlib.sha256(data.encode()).hexdigest()[:16]
    assert got == pin, (model, repo, got)
print("First requests OK")
