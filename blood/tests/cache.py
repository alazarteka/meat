"""Cache behaviour across rebases, with real repositories and a simulated provider."""

import json
import os
import pathlib
import re
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

binary = pathlib.Path(
    os.getenv("MEAT_BINARY", pathlib.Path(__file__).resolve().parents[1] / "bin/meat")
).resolve()


class Mock(BaseHTTPRequestHandler):
    """Submits a plan that depends only on the structure of the diff."""

    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.calls += 1
        plan = {"remove": [], "fold": [], "replace": [], "summary": "s"}
        text = str(body["input"][0]["content"]).split("```diff\n")[1]
        starts = [
            int(n) for n in re.findall(r"^ *(\d+)\|diff --git ", text, flags=re.M)
        ]
        if self.server.drop_first and len(starts) > 1:
            plan["remove"] = [{"start_line": starts[0], "end_line": starts[1] - 1}]
        quoted = re.search(r"commit ([0-9a-f]{8})", text)
        if self.server.quote and quoted:
            plan["summary"] = "Shows " + quoted[1]
        item = {
            "type": "function_call",
            "call_id": str(self.server.calls),
            "name": "submit",
            "arguments": json.dumps(plan),
        }
        response = {
            "output": [item],
            "usage": {"input_tokens": 1, "output_tokens": 1},
        }
        event = {"type": "response.completed", "response": response}
        self.send_response(200)
        self.end_headers()
        self.wfile.write(f"data: {json.dumps(event)}\n\n".encode())


def main(wd, server):
    repo = wd / "repo"
    repo.mkdir()
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(
        OPENAI_API_KEY="demo",
        OPENAI_BASE_URL=f"http://127.0.0.1:{server.server_port}",
        GIT_CONFIG_GLOBAL=os.devnull,
        GIT_CONFIG_NOSYSTEM="1",
    )
    clock = 1700000000

    def git(*args):
        nonlocal clock
        clock += 60  # every commit gets its own date, and so its own id
        who = {
            f"GIT_{role}_{key}": value
            for role in ("AUTHOR", "COMMITTER")
            for key, value in (
                ("NAME", "t"),
                ("EMAIL", "t@t"),
                ("DATE", f"{clock} +0000"),
            )
        }
        return subprocess.run(
            ["git", "-c", "core.autocrlf=false", *args],
            cwd=repo,
            env=dict(env, **who),
            check=True,
            capture_output=True,
        ).stdout

    def write(name, edits=(), end="\n", size=100, width=0):
        rows = [f"row {i}{'x' * width}" for i in range(size)]
        for i, text in dict(edits).items():
            rows[i] = text
        (repo / name).write_bytes("".join(r + end for r in rows).encode())

    def commit(message, *flags):
        git("add", "-A")
        git("commit", "-q", *flags, "-m", message)

    def meat(cache, rev, *flags):
        piped = {"input": rev} if isinstance(rev, bytes) else {}
        if not piped:
            flags = (*flags, rev)
            piped = {"stdin": subprocess.DEVNULL}
        before = server.calls
        out = subprocess.run(
            [binary, "-json", "-model", "gpt-test", *flags],
            cwd=repo,
            env=dict(env, MEAT_CACHE=str(cache)),
            check=True,
            capture_output=True,
            timeout=20,
            **piped,
        ).stdout
        return out, server.calls - before

    def check(cache, name, rev, hit):
        """A hit must print exactly what a fresh run would."""
        out, calls = meat(cache, rev)
        assert (calls == 0) == hit, f"{name}: {calls} calls, wanted hit={hit}"
        assert out == meat("", rev, "-no-cache")[0], f"{name}: stale output"
        assert b"volatile" not in out

    def rebase(source, branch, change):
        git("checkout", "-q", "-B", branch + "-base", "main")
        change()
        commit("upstream")
        git("checkout", "-q", "-B", branch, source)
        git("rebase", "-q", branch + "-base")

    git("init", "-q", "-b", "main")
    for name in ("a.txt", "b.txt"):
        write(name)
    write("crlf.txt", end="\r\n")
    write("big.txt", end="\r\n", size=6000, width=100)
    (repo / "data.bin").write_bytes(b"\0\1\2")
    commit("base")
    git("checkout", "-q", "-b", "feature")
    write("a.txt", {50: "changed"})
    write("b.txt", {50: "changed too"})
    commit("feature\n\ncommit " + "1" * 40 + "\nindex abc1234..def5678")
    git("checkout", "-q", "-b", "crlf", "main")
    write("crlf.txt", {50: "changed"}, end="\r\n")
    commit("crlf")
    git("checkout", "-q", "-b", "chunked", "main")
    edits = {i: f"changed {i} {'y' * 100}" for i in range(100, 5000)}
    write("big.txt", edits, end="\r\n", size=6000, width=100)
    write("a.txt", {50: "changed"})
    commit("chunked")
    git("checkout", "-q", "-b", "binary", "main")
    write("a.txt", {50: "changed"})
    (repo / "data.bin").write_bytes(b"\0\1\3")
    commit("binary")
    git("checkout", "-q", "-b", "side", "main")
    write("side.txt")
    commit("side")
    git("checkout", "-q", "-b", "merge", "main")
    write("a.txt", {50: "changed"})
    commit("trunk")
    git("merge", "-q", "--no-ff", "-m", "merge", "side")

    for server.drop_first in (False, True):
        cache = wd / f"cache-{server.drop_first}"
        check(cache, "first run", "feature", False)
        check(cache, "identical", "feature", True)
        rebase("feature", "other-file", lambda: write("c.txt"))
        check(cache, "rebase, other file", "other-file", True)
        rebase("feature", "below", lambda: write("b.txt", {90: "upstream"}))
        check(cache, "rebase, same file", "below", True)
        git("commit", "-q", "--amend", "--no-edit", "--reset-author")
        check(cache, "amend", "below", True)
        git("checkout", "-q", "-B", "picked", "other-file-base")
        git("cherry-pick", "feature")
        check(cache, "cherry-pick", "picked", True)
        git("commit", "-q", "--amend", "-m", "reworded")
        check(cache, "reworded", "picked", False)
        git("checkout", "-q", "-B", "edited", "feature")
        write("a.txt", {50: "changed!"})
        git("commit", "-q", "-a", "--amend", "--no-edit")
        check(cache, "one changed line", "edited", False)
        rebase("feature", "above", lambda: write("b.txt", {0: "new\nrows"}))
        check(cache, "rebase, lines above", "above", False)

        check(cache, "piped, first run", git("diff", "main", "feature"), False)
        check(
            cache, "piped, rebased", git("diff", "below-base", "below"), True
        )
        check(cache, "range", "below-base..below", True)

        for source, name in (("crlf", "crlf.txt"), ("chunked", "big.txt")):
            size, width = (6000, 100) if source == "chunked" else (100, 0)
            check(cache, source, source, False)
            change = {size - 10: "upstream"}
            rebase(
                source,
                source + "-moved",
                lambda: write(name, change, end="\r\n", size=size, width=width),
            )
            check(cache, source + " rebased", source + "-moved", True)

        check(cache, "binary", "binary", False)
        rebase("binary", "binary-moved", lambda: write("c.txt"))
        check(cache, "binary rebased", "binary-moved", True)
        (repo / "data.bin").write_bytes(b"\0\1\4")
        git("commit", "-q", "-a", "--amend", "--no-edit")
        check(cache, "binary content", "binary-moved", False)

        check(cache, "merge", "merge", False)
        git("checkout", "-q", "-B", "merge-again", "merge")
        git("commit", "-q", "--amend", "--no-edit")
        check(cache, "merge amended", "merge-again", True)
    print("Cache survives rebase, amend and cherry-pick OK")

    server.drop_first = False
    cache = wd / "damaged"
    out, _ = meat(cache, "feature")
    (entry,) = cache.iterdir()
    good = entry.read_bytes()
    plain = json.dumps(json.loads(good)["result"]).encode()
    for data in (b"", good[: len(good) // 2], good[:-1], b"\xff\0", b"[]", plain):
        entry.write_bytes(data)
        assert meat(cache, "below")[1] == 1, data[:40]
        assert entry.read_bytes() != data, "a damaged entry must be replaced"
    assert meat(cache, "feature") == (out, 0)
    print("Damaged and old cache entries miss OK")

    server.quote = True
    cache = wd / "quoted"
    check(cache, "quoted id", "feature", False)
    check(cache, "quoted id, identical", "feature", True)
    check(cache, "quoted id, rebased", "below", False)
    print("Summary quoting an outdated id misses OK")


with (
    tempfile.TemporaryDirectory() as tmp,
    HTTPServer(("127.0.0.1", 0), Mock) as httpd,
):
    httpd.calls, httpd.drop_first, httpd.quote = 0, False, False
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    main(pathlib.Path(tmp), httpd)
    httpd.shutdown()
