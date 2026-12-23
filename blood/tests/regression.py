"""CLI regression suite captured from meat.dev at f39f41dfe7b5b37a12b35fdfbaecc7e779855bd3."""

import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
BINARY = Path(os.getenv("MEAT_BINARY", ROOT / "bin/meat")).resolve()
CASES = (ROOT / "testdata/upstream.jsonl").read_text().splitlines()


class GoCompatibility(unittest.TestCase):
    maxDiff = 1200


def replay(case):
    def test(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "plan.json").write_text(json.dumps(case["plan"]))
            result = subprocess.run(
                [BINARY, "-json", "-plan", "plan.json"],
                check=False,
                cwd=tmp,
                input=case["diff"].encode(),
                capture_output=True,
                timeout=15,
            )
        self.assertEqual(
            result.returncode,
            0 if case["accepted"] else 1,
            result.stderr.decode()[:400],
        )
        if case["accepted"]:
            self.assertEqual(
                json.loads(result.stdout)["smart_diff"].encode(),
                case["expected"].encode(),
            )
        else:
            self.assertTrue(result.stderr.startswith(b"meat: "))
            self.assertFalse(result.stdout)

    return test


if len(CASES) != 179:
    raise ValueError("Incomplete upstream regression corpus")
for index, line in enumerate(CASES, 1):
    case = json.loads(line)
    label = case["test"].split(".Test")[-1].replace(".", "_")
    setattr(GoCompatibility, f"test_{index:03}_{label}", replay(case))

if __name__ == "__main__":
    unittest.main()
