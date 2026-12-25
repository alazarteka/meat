"""No external services or credentials. Run after blood build -o bin/meat."""

import json
import os
import pathlib
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

binary = pathlib.Path(__file__).resolve().parents[1] / "bin/meat"
calls = []
plan = {"remove": [], "fold": [], "replace": [], "summary": "Change the limit"}

# What the client has received when the server closes the connection.
event = b'data: {"type": "response.output_item.done", "item": {}}\n\n'
partial = {
    "no reply": b"",
    "inside length": b"HTTP/1.1 200 OK\r\nContent-Length: 999\r\n\r\n" + event,
    "inside chunk": b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n3e7\r\n"
    + event,
    "inside stream": b"HTTP/1.1 200 OK\r\n\r\n" + event,
    "inside refusal": b"HTTP/1.1 401 No\r\nContent-Length: 999\r\n\r\n{",
}


class Mock(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        failure = self.server.failures.pop(0) if self.server.failures else None
        if failure in partial:
            self.wfile.write(partial[failure])
            return
        if failure:
            self.send_response(failure)
            self.end_headers()
            return
        calls.append(body)
        anth = self.path == "/v1/messages"
        assert anth or self.path == "/v1/responses"
        assert self.headers["x-api-key" if anth else "Authorization"] == (
            "demo" if anth else "Bearer demo"
        )
        assert len(body["tools"]) == 4
        assert len(body.get("system", body.get("instructions"))) > 16000
        history = body["messages" if anth else "input"]
        step = (len(history) - 1) // 2
        if step == 1:
            assert "limit = 2" in str(history[-1]), history[-1]
        if step == 2:
            assert "invalid" in str(history[-1])
        if step == 3:
            assert "Retention" in str(history[-1])
        name, args = [
            ("read_file", {"path": "config.py"}),
            ("submit", dict(plan, remove=[{"start_line": 0, "end_line": 4}])),
            ("preview_plan", {"remove": [], "fold": [], "replace": []}),
            ("submit", plan),
        ][min(step, 3)]
        usage = {"input_tokens": 10, "output_tokens": 4}
        if anth:
            item = {"type": "tool_use", "id": str(step), "name": name, "input": args}
            data = json.dumps({"content": [item], "usage": usage})
        else:
            item = {
                "type": "function_call",
                "call_id": str(step),
                "name": name,
                "arguments": json.dumps(args),
            }
            data = (
                "data: "
                + json.dumps(
                    {
                        "type": "response.completed",
                        "response": {"output": [item], "usage": usage},
                    }
                )
                + "\n\n"
            )
        self.send_response(200)
        self.end_headers()
        self.wfile.write(data.encode())


with tempfile.TemporaryDirectory() as wd, HTTPServer(("127.0.0.1", 0), Mock) as server:
    server.failures = []
    threading.Thread(target=server.serve_forever, daemon=True).start()

    def run(*args, input=None):
        return subprocess.run(
            args,
            cwd=wd,
            env=env,
            text=True,
            input=input,
            capture_output=True,
            check=True,
            timeout=20,
        ).stdout

    env = dict(
        os.environ,
        MEAT_CACHE=wd + "/cache",
        OPENAI_API_KEY="demo",
        ANTHROPIC_API_KEY="demo",
        OPENAI_BASE_URL=f"http://127.0.0.1:{server.server_port}",
        ANTHROPIC_BASE_URL=f"http://127.0.0.1:{server.server_port}/v1",
    )
    run("git", "init", "-q")
    f = pathlib.Path(wd) / "config.py"
    f.write_text("limit = 1\n")
    run("git", "add", ".")
    run(
        "git",
        "-c",
        "user.name=Test",
        "-c",
        "user.email=test@example.com",
        "commit",
        "-qm",
        "init",
    )
    f.write_text("import os\nlimit = 2\n")
    for model in ["gpt-test", "claude-test"]:
        calls.clear()
        args = (binary, "-json", "-model", model, "-w")
        result = json.loads(run(*args))
        assert result["input_tokens"] == 40 and result["output_tokens"] == 16, result
        assert (
            "import os" not in result["smart_diff"]
            and "+limit = 2" in result["smart_diff"]
        )
        assert len(calls) == 4 and json.loads(run(*args)) == result and len(calls) == 4
        print(model, "OK")
    run("git", "add", "config.py")
    run(binary, "-json", "-model", "gpt-test", "-no-cache", "-staged")
    assert len(calls) == 8
    run(
        "git",
        "-c",
        "user.name=Test",
        "-c",
        "user.email=test@example.com",
        "commit",
        "-qm",
        "second",
    )
    for revision in ["HEAD", "HEAD~1..HEAD", "HEAD~1...HEAD"]:
        answer = json.loads(run(binary, "-json", "-model", "gpt-test", revision))
        assert "+limit = 2" in answer["smart_diff"]
    print("Git commit, ranges and staged input OK")
    large = "diff --git a/log b/log\n--- a/log\n+++ b/log\n@@ -0,0 +1,510 @@\n"
    large += "".join(f"+entry_{i} = '{'a' * 1000}'\n" for i in range(510))
    calls.clear()
    answer = json.loads(run(binary, "-json", "-model", "gpt-test", input=large))
    assert answer["smart_diff"].count("diff --git") == 1
    assert answer["smart_diff"].count("+entry_") == 510
    assert answer["elision"] == "kept 510/510 changed lines in 1/1 files"
    assert answer["input_tokens"] == 100 and len(calls) == 10
    print("Large diff merge and refinement OK")
    server.failures = [429]
    calls.clear()
    assert (
        json.loads(run(binary, "-json", "-model", "gpt-test", "-no-cache", "HEAD"))[
            "summary"
        ]
        == plan["summary"]
    )
    assert len(calls) == 4 and not server.failures
    for model, last in [("gpt-test", "inside stream"), ("claude-test", "no reply")]:
        # None answers normally, so every turn loses one connection.
        server.failures = ["no reply", None, "inside length", None, "inside chunk"]
        server.failures += [None, last]
        calls.clear()
        run(binary, "-json", "-model", model, "-no-cache", "HEAD")
        assert len(calls) == 4 and not server.failures
    print("Dropped connection retry OK")
    for failure in [401, "inside refusal"]:
        server.failures = [failure]
        calls.clear()
        bad = subprocess.run(
            [binary, "-json", "-model", "gpt-test", "-no-cache", "HEAD"],
            check=False,
            cwd=wd,
            env=env,
            capture_output=True,
            timeout=10,
        )
        assert bad.returncode == 1 and not calls and not server.failures
        assert b"demo" not in bad.stderr
    print("Transient retry and permanent failure OK")
    server.shutdown()
