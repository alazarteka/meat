"""What a review must keep and hide, whichever model wrote it.

By default no model is asked: the reviewed plans, or an empty one, must satisfy the
expectations. MEAT_E2E=1 asks the configured model, which costs money and varies.
"""

import json
import os
import pathlib
import re
import subprocess
import tempfile

root = pathlib.Path(__file__).resolve().parents[1]
binary = pathlib.Path(os.getenv("MEAT_BINARY", root / "bin/meat")).resolve()
live = os.getenv("MEAT_E2E") == "1"

# keep: each entry must show, or any one of a tuple. hide: none may show.
# most: the largest share of changed rows, in percent, set above what real runs kept.
cases = {
    "live/token": {
        "keep": ["rand.Read"],
        "hide": ["import (", '"math/rand"', '"crypto/rand"', '"encoding/hex"', '"fmt"'],
    },
    "live/util": {
        "keep": ["sort.Strings", "strings.Join"],
        "hide": ["import (", '"fmt"', '"sort"', '"strings"'],
    },
    "live/plugin": {
        "keep": [
            "@pytest.hookimpl",
            "def pytest_configure",
            "warnings.warn(",
            "pytester.runpytest",
            "assert result.ret == 0",
        ],
        "hide": ["import warnings", "import pytest"],
    },
    "live/serve": {
        "keep": ["net.Listen", 'override != ""', "port = 8080", "fmt.Errorf"],
        "hide": [],
    },
    "python/django-526b1b414d8e": {
        "most": 80,
        "keep": [
            "def split_header_value",
            "value.split(sep)",
            "part.strip()",
            "yield stripped",
            (
                'split_header_value(response.get("Cache-Control"',
                'split_header_value(response.headers["Cache-Control"]',
                "newheaders = [newheader.strip() for newheader in newheaders]",
            ),
            (
                "self.assertNotEqual(key_a, key_b)",
                'split_header_value(value, sep=";")',
                'header.lower() != "no-store"',
            ),
        ],
        "hide": [
            "from django.utils.cache import",
            "from django.utils.http import",
            "-    cc_delim_re,",
            "+    get_max_age,",
            "+    split_header_value,",
        ],
    },
    "python/flask-c17f37939073": {
        "most": 90,
        "keep": [
            "def session(self) -> SessionMixin",
            "self._session.accessed = True",
            "return self._session",
            "accessed = False",
            ("ctx._session", "session=self._session", "if self._session is None"),
            (
                "request_ctx._session.accessed",
                '"cookie" in rv.vary',
                "sets session.accessed",
            ),
        ],
        "hide": ["from flask.globals import", "from flask.testing import"],
    },
    "python/pytest-b4e846616cbb": {
        "most": 90,
        "keep": [
            "def _catch_configured_warnings",
            'self.getini("filterwarnings")',
            "self._catch_configured_warnings(record=False)",
            "config._catch_configured_warnings(record=record)",
            "filterwarnings =",
            "warnings.warn(",
            ('pluginmanager.hasplugin("warnings")', "pytest_configure.call_historic"),
            ("assert_outcomes(passed=1)", "no_fnmatch_line"),
        ],
        "hide": [
            "from contextlib import ExitStack",
            "import sys",
            "from _pytest.config import apply_warning_filters",
            "        import warnings",
            "        import pytest",
        ],
    },
}


def packed(text):
    """Added rows with several statements on one line, which only a rewrite makes."""
    rows = [row[1:].strip() for row in text.splitlines() if row.startswith("+")]
    return [r for r in rows if not r.startswith("for ") and ";" in r.split("//")[0]]


failures = 0
with tempfile.TemporaryDirectory() as tmp:
    empty = pathlib.Path(tmp, "empty.json")
    empty.write_text('{"remove": [], "replace": [], "fold": []}')
    for name, want in cases.items():
        path = root / "testdata" / name
        plan = pathlib.Path(f"{path}.plan.json")
        offline = ["-plan", str(plan if plan.exists() else empty)]
        done = subprocess.run(
            [binary, "-json", "-no-cache", *([] if live else offline)],
            cwd=tmp,
            input=pathlib.Path(f"{path}.diff").read_text(),
            text=True,
            capture_output=True,
            check=False,
            timeout=900,
        )
        assert done.returncode == 0, (name, done.stderr)
        result = json.loads(done.stdout)
        text = result["smart_diff"]
        wrong = [f"hides {k}" for k in want["keep"] if not any(
            one in text for one in ([k] if isinstance(k, str) else k)
        )]
        wrong += [f"shows {h}" for h in want["hide"] if h in text]
        kept, total = map(int, re.match(r"kept (\d+)/(\d+)", result["elision"]).groups())
        if kept * 100 > total * want.get("most", 100):
            wrong.append(f"kept {kept}/{total}, over {want['most']}%")
        if name == "live/serve":
            wrong += [f"packs statements: {row}" for row in packed(text)]
        failures += bool(wrong)
        print("FAIL" if wrong else "ok", name, result["elision"], *wrong, sep="  ")
raise SystemExit(failures > 0)
