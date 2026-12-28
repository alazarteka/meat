"""The command line, as a person or a script sees it. No external services or credentials."""

import json
import os
import pathlib
import pty
import re
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

binary = pathlib.Path(
    os.getenv("MEAT_BINARY", pathlib.Path(__file__).resolve().parents[1] / "bin/meat")
).resolve()
plan = {"remove": [], "replace": [], "fold": [], "summary": "Changed it"}


class Provider(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.seen.append(body)
        call = {"type": "function_call", "call_id": "c", "name": "submit"}
        call["arguments"] = json.dumps(plan)
        reply = {"status": "completed", "output": [call]}
        reply["usage"] = {"input_tokens": 70, "output_tokens": 7}
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(reply).encode())


with (
    tempfile.TemporaryDirectory() as tmp,
    HTTPServer(("127.0.0.1", 0), Provider) as server,
):
    server.seen = []
    threading.Thread(target=server.serve_forever, daemon=True).start()
    repo = pathlib.Path(tmp, "repo")
    home = pathlib.Path(tmp, "home")
    outside = pathlib.Path(tmp, "outside")
    for path in [repo, home, outside]:
        path.mkdir()
    env = {"PATH": os.environ["PATH"], "HOME": str(home), "TERM": "xterm"}
    env |= {"GIT_CONFIG_NOSYSTEM": "1", "GIT_CEILING_DIRECTORIES": tmp}
    env |= {"OPENAI_BASE_URL": f"http://127.0.0.1:{server.server_port}"}
    env |= {"OPENAI_API_KEY": "demo", "MEAT_CACHE": ""}

    def git(*args):
        who = ["-c", "user.name=t", "-c", "user.email=t@example.com"]
        subprocess.run(["git", *who, *args], cwd=repo, env=env, check=True, stdout=-3)

    def meat(*args, stdin=subprocess.DEVNULL, cwd=repo, **more):
        feed = {"input": stdin} if isinstance(stdin, bytes) else {"stdin": stdin}
        done = subprocess.run(
            [binary, *args],
            cwd=cwd,
            env=env | more,
            capture_output=True,
            timeout=20,
            check=False,
            **feed,
        )
        return done.returncode, done.stdout.decode(errors="replace"), done.stderr.decode()

    def terminal(*args, **more):
        """Runs with both outputs on a terminal and returns all of what it showed."""
        main, side = pty.openpty()
        proc = subprocess.Popen(
            [binary, *args],
            cwd=repo,
            env=env | more,
            stdin=subprocess.DEVNULL,
            stdout=side,
            stderr=side,
        )
        os.close(side)
        shown = b""
        while True:
            try:
                part = os.read(main, 65536)
            except OSError:
                break
            if not part:
                break
            shown += part
        os.close(main)
        assert proc.wait(20) == 0, shown
        return shown.decode().replace("\r\n", "\n")

    def refused(code, message, *args, **more):
        got = meat(*args, **more)
        assert got[0] == code and got[1] == "" and message in got[2], (args, got)

    git("init", "-q", "-b", "main")
    pathlib.Path(repo, "a.txt").write_text("one\n")
    git("add", ".")
    git("commit", "-qm", "first")
    pathlib.Path(repo, "a.txt").write_text("two\n")
    git("commit", "-qam", "second")

    # Mistakes on the command line.
    refused(2, "flag provided but not defined: -nope", "-nope")
    refused(2, "flag needs an argument: -model", "-model")
    refused(2, "invalid boolean value", "-json=maybe")
    refused(1, "meat: -staged and -w are mutually exclusive", "-staged", "-w")
    refused(1, "meat: -staged/-w cannot be combined with a revision", "-w", "HEAD")
    refused(1, "want at most one revision, got 2", "HEAD", "HEAD~1")
    for flag in ["-h", "-help", "--help"]:
        code, out, err = meat(flag)
        assert code == 0 and "Usage:" in out + err and "MEAT_CACHE" in out + err

    # Nothing to read, and git saying no.
    refused(1, "meat: no diff to read (staged; nothing staged?)", "-staged")
    refused(1, "meat: no diff to read (worktree; no unstaged changes?)", "-w")
    refused(1, "meat: no diff to read (stdin)", stdin=b" \n")
    refused(1, "meat: no diff to read (HEAD..HEAD)", "HEAD..HEAD")
    refused(1, 'meat: reading "absent": git show', "absent")
    refused(1, "unknown revision", "absent")
    refused(1, "reading HEAD (are you in a git repo?): git show", cwd=outside)
    refused(1, "not a git repository", cwd=outside)
    refused(1, "credentials", OPENAI_BASE_URL="", OPENAI_API_KEY="")
    refused(1, "limit", stdin=b"+" * (4 * 1024 * 1024 + 1))
    refused(1, "combined", stdin=b"diff --cc a\n@@@ -1,1 -1,1 +1,1 @@@\n- a\n -b\n++c\n")
    assert not server.seen

    # Plain output, with the footer kept apart from it.
    code, out, err = meat()
    want = "# Changed it\n# kept 2/2 changed lines in 1/1 files\n\ncommit "
    assert code == 0 and out.startswith(want) and out.endswith("\n-one\n+two\n"), out
    assert re.fullmatch(r"\nmeat: tokens in=70 out=7 in [\d.]+s\n", err), err
    assert server.seen[-1]["model"] == "gpt-5.6-sol"
    for args in [["HEAD"], ["--model=gpt-x", "HEAD"], ["-model", "gpt-x"]]:
        assert meat(*args)[1] == out
    assert [r["model"] for r in server.seen[-2:]] == ["gpt-x", "gpt-x"]
    meat(MEAT_MODEL="gpt-env")
    meat("-model", "gpt-flag", MEAT_MODEL="gpt-env")
    assert [r["model"] for r in server.seen[-2:]] == ["gpt-env", "gpt-flag"]

    # JSON: one object, and nothing about lines kept when there were none.
    mode = b"diff --git a/x b/x\nold mode 100644\nnew mode 100755\n"
    for flag in ["-json", "--json", "-json=true"]:
        code, out, err = meat(flag)
        result = json.loads(out)
        assert result["summary"] == "Changed it" and result["input_tokens"] == 70
        assert result["elision"].startswith("kept 2/2") and "\x1b" not in out
    assert "elision" not in json.loads(meat("-json", stdin=mode)[1])
    assert meat(stdin=mode)[1] == "# Changed it\n\n" + mode.decode()

    # A range is one diff, a merge is what it brought in, and a file can be odd bytes.
    assert "commit " not in meat("HEAD~1..HEAD")[1]
    git("checkout", "-qb", "side", "HEAD~1")
    pathlib.Path(repo, "b.txt").write_text("side\n")
    git("add", ".")
    git("commit", "-qm", "side")
    git("checkout", "-q", "main")
    git("merge", "-q", "--no-ff", "-m", "merge", "side")
    out = meat()[1]
    assert "+side\n" in out and "+two" not in out
    odd = b"diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-caf\xe9\n+tea\n"
    code, out, err = meat(stdin=odd)
    assert code == 0 and out.endswith("\n-caf\ufffd\n+tea\n"), (out, err)

    # A plan that breaks a rule is refused, or repaired by showing more.
    loose = pathlib.Path(tmp, "loose.json")
    loose.write_text(json.dumps({"remove": [], "fold": [{"start_line": 5, "end_line": 6}]}))
    pair = b"diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-one\n+two\n"
    refused(1, "must all be JSON arrays", "-plan", str(loose))
    code, out, err = meat("-plan", str(loose), "-repair", stdin=pair)
    assert code == 0 and out.endswith("\n-one\n+two\n"), (out, err)
    assert err == "meat: shows 2 more changed lines than the plan asked for\n", err
    refused(1, "-repair needs -plan", "-repair")

    # The staged and unstaged changes.
    pathlib.Path(repo, "a.txt").write_text("three\n")
    assert "+three\n" in meat("-w")[1]
    git("add", ".")
    assert "+three\n" in meat("-staged")[1]

    # The cache answers without the provider, and -no-cache asks again.
    saved = {"MEAT_CACHE": str(pathlib.Path(tmp, "cache"))}
    first = meat(**saved)
    count = len(server.seen)
    again = meat(**saved, OPENAI_BASE_URL="", OPENAI_API_KEY="")
    assert again[:2] == first[:2] and len(server.seen) == count
    assert re.fullmatch(r"\nmeat: cached \(sha [0-9a-f]{12}\)\n", again[2]), again
    assert "tokens in=70" in meat("-no-cache", **saved)[2]
    assert "tokens in=70" in meat("-model", "gpt-other", **saved)[2]
    assert len(server.seen) == count + 2
    folder = pathlib.Path(tmp, "elsewhere")
    refused(1, "credentials", MEAT_CACHE=str(folder), OPENAI_BASE_URL="", OPENAI_API_KEY="")
    assert not list(folder.glob("*.json"))

    # An agent numbers a diff, saves its plan, and a plain meat shows the result
    # without credentials. A plan for another diff is refused.
    offline = {**saved, "OPENAI_BASE_URL": "", "OPENAI_API_KEY": ""}
    rules = meat("-rules", **offline)[1]
    assert "## Edit protocol" in rules and "preview_plan" not in rules
    out = meat("-number", "HEAD~1", **offline)[1]
    ident = re.search(r"meat -save ([0-9a-f]{12}) HEAD~1 <<", out)[1]
    row = int(re.search(r"^(\d+)\|\+two$", out, flags=re.M)[1])
    drop = {"remove": [{"start_line": row, "end_line": row}], "summary": "By an agent"}
    text = json.dumps(drop).encode()
    code, out, err = meat("-save", ident, "HEAD~1", stdin=text, **offline)
    assert (code, out) == (0, "saved, kept 1/2 changed lines in 1/1 files\n"), (out, err)
    out = meat("HEAD~1", **offline)[1]
    assert out.startswith("# By an agent\n# kept 1/2") and "+two" not in out, out
    assert "# Changed it" in meat("HEAD~1", "-model", "gpt-5.6-sol", **saved)[1]
    refused(1, "run meat -number again", "-save", ident, "HEAD", stdin=text, **offline)
    refused(1, "summary must not be empty", "-save", ident, "HEAD~1", stdin=b"{}", **offline)
    refused(1, "invalid plan", "-save", ident, "HEAD~1", stdin=b"plan", **offline)
    refused(1, "nowhere to save", "-save", ident, "HEAD~1", stdin=text, MEAT_CACHE="")
    # A model asked again replaces the agent's result.
    assert "# Changed it" in meat("HEAD~1", "-no-cache", **saved)[1]
    assert "# Changed it" in meat("HEAD~1", **offline)[1]

    # On a terminal: one line of progress that is wiped, git's colors, git's pager.
    shown = terminal("HEAD~1", GIT_PAGER="cat")
    assert "\r\x1b[Kmeat: thinking (turn 1)" in shown, shown
    assert "\r\x1b[Kmeat: submitting" in shown
    page = shown[shown.rindex("\r\x1b[K") + 4 :]
    assert page.startswith("\x1b[33m# Changed it\x1b[m\n# kept 2/2"), page
    for line in ["\x1b[1mdiff --git", "\x1b[36m@@ ", "\x1b[31m-one\x1b[m\n"]:
        assert "\n" + line in page, page
    assert "\n\x1b[32m+two\x1b[m\n" in page
    git("config", "color.diff.new", "blue")
    assert "\x1b[34m+two\x1b[m" in terminal("HEAD~1", GIT_PAGER="cat")
    git("config", "color.ui", "never")
    page = terminal("HEAD~1", GIT_PAGER="cat")
    assert "\n+two\n" in page and "\x1b[3" not in page
    paged = terminal("HEAD~1", GIT_PAGER="sed 's/^/P:/'; echo LESS=$LESS")
    assert "P:# Changed it" in paged and "LESS=FRX" in paged
    mine = terminal("HEAD~1", GIT_PAGER="cat >/dev/null; echo LESS=$LESS", LESS="S")
    assert "LESS=S" in mine and "+two" not in mine
    assert "+two" in terminal("HEAD~1", GIT_PAGER="no-such-pager-here")
    assert "thinking" not in terminal("-json", "HEAD~1")
    server.shutdown()
print("PASS cli")
