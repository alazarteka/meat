"""No external services or credentials. Run after blood build -o bin/meat."""

import json
import os
import pathlib
import subprocess
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, HTTPServer, ThreadingHTTPServer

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
            self.wfile.write(b'{"error": "no access for demo"}')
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
            assert "invalid edit plan: remove[0]" in str(history[-1])
            assert not anth or history[-1]["content"][0]["is_error"] is True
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


class ChunkMock(BaseHTTPRequestHandler):
    """Serves the chunks of one diff at once. server.script(chunk, turn, flying, mock) may answer first."""

    def log_message(self, *args):
        pass

    def do_POST(self):
        s = self.server
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        chunk = int(body["input"][0]["content"].split("+++ b/part")[1][0])
        turn = (len(body["input"]) - 1) // 2
        with s.lock:
            s.flying += 1
            s.peak = max(s.peak, s.flying)
            s.seen.append((chunk, turn))
            flying = s.flying
        try:
            status = s.script(chunk, turn, flying)
        finally:
            with s.lock:
                s.flying -= 1
        if status != 200:
            self.send_response(status)
            self.end_headers()
            return
        name = "submit" if turn else "read_file"
        args = dict(
            plan, summary=f"Part {chunk}", remove=[{"start_line": 5, "end_line": 303}]
        )
        item = {
            "type": "function_call",
            "call_id": "c",
            "name": name,
            "arguments": json.dumps(args if turn else {"path": "config.py"}),
        }
        usage = {"input_tokens": 10**chunk, "output_tokens": 1}
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps({"output": [item], "usage": usage}).encode())


def chunk_run(script, count=4):
    """Abridges a diff of count chunks, returning the process, its seconds and the server."""
    diff = "".join(
        f"diff --git a/part{i} b/part{i}\n--- a/part{i}\n+++ b/part{i}\n@@ -0,0 +1,300 @@\n"
        + f"+part_{i} = '{'a' * 1000}'\n" * 300
        for i in range(count)
    )
    with ThreadingHTTPServer(("127.0.0.1", 0), ChunkMock) as s:
        s.daemon_threads = True
        s.block_on_close = False
        s.lock, s.flying, s.peak, s.seen, s.script = threading.Lock(), 0, 0, [], script
        threading.Thread(target=s.serve_forever, daemon=True).start()
        start = time.monotonic()
        done = subprocess.run(
            [binary, "-json", "-model", "gpt-test", "-no-cache"],
            input=diff,
            text=True,
            capture_output=True,
            timeout=40,
            env=dict(
                os.environ,
                MEAT_CACHE="",
                OPENAI_API_KEY="demo",
                OPENAI_BASE_URL=f"http://127.0.0.1:{s.server_port}",
            ),
        )
        s.shutdown()
        return done, time.monotonic() - start, s


def chunk_tests():
    def merged(done, tokens):
        assert done.returncode == 0, done.stderr
        result = json.loads(done.stdout)
        assert result["summary"] == "Part 0 Part 1 Part 2 Part 3", result["summary"]
        files = [x for x in result["smart_diff"].splitlines() if x.startswith("diff")]
        assert files == [f"diff --git a/part{i} b/part{i}" for i in range(4)], files
        assert result["input_tokens"] == tokens, result["input_tokens"]
        assert result["output_tokens"] == sum(map(int, str(tokens)))

    # Replies that end in reverse order still merge in diff order. The barrier
    # only opens once all four chunks are in flight.
    meet = threading.Barrier(4)

    def reverse(chunk, turn, flying):
        if turn == 0:
            meet.wait(15)
        time.sleep(0.1 * (3 - chunk))
        return 200

    done, _, s = chunk_run(reverse)
    merged(done, 2222)
    assert s.peak == 4 and len(s.seen) == 8

    def crowded(chunk, turn, flying):
        time.sleep(0.05)
        return 429 if flying > 1 else 200

    done, _, s = chunk_run(crowded)
    merged(done, 2222)

    # A chunk that runs out of retries beside its siblings runs again by
    # itself, and the tokens of its first try still count.
    failures = [500] * 4

    def flaky(chunk, turn, flying):
        time.sleep(0.05)
        return failures.pop() if chunk == 2 and turn == 1 and failures else 200

    done, _, s = chunk_run(flaky)
    merged(done, 2322)
    assert not failures and s.seen.count((2, 0)) == 2

    # A permanent failure ends the transfers of the other chunks.
    def refused(chunk, turn, flying):
        time.sleep(0.2 if chunk == 1 else 30)
        return 401

    done, seconds, s = chunk_run(refused)
    assert done.returncode == 1 and "chunk 2/4: provider request" in done.stderr
    assert seconds < 5 and len(s.seen) == 4, (seconds, s.seen)
    print("Concurrent chunks OK")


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
    # Cut down to one piece, it still counts against the whole diff.
    imports = "diff --git a/i.py b/i.py\n--- a/i.py\n+++ b/i.py\n@@ -0,0 +1,18000 @@\n"
    imports += "".join(f"+import module_{i:020}\n" for i in range(18000))
    small = "diff --git a/log b/log\n--- a/log\n+++ b/log\n@@ -1 +1 @@\n-a = 1\n+a = 2\n"
    calls.clear()
    done = run(binary, "-json", "-model", "gpt-test", input=imports + small)
    answer = json.loads(done)
    assert answer["elision"] == "kept 2/18002 changed lines in 1/2 files", answer
    assert answer["smart_diff"] == small and len(calls) < 10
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
        assert b"provider request failed: openai API 401: " in bad.stderr, bad.stderr
        assert b"demo" not in bad.stderr
    server.failures = [500] * 4
    bad = subprocess.run(
        [binary, "-json", "-model", "claude-test", "-no-cache", "HEAD"],
        check=False,
        cwd=wd,
        env=env,
        capture_output=True,
        timeout=20,
    )
    assert b"after 4 attempts: anthropic API 500: " in bad.stderr, bad.stderr
    assert bad.returncode == 1 and not server.failures
    print("Transient retry and permanent failure OK")
    server.shutdown()
chunk_tests()
