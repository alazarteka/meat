# meat in Blood

A native Blood port of [alazarteka/meat](https://github.com/alazarteka/meat/tree/f39f41dfe7b5b37a12b35fdfbaecc7e779855bd3) for reading Git diffs. The model selects original lines to hide, fold or shorten. Blood validates the edits and renders the result. An abridged diff can omit important behavior and has stale hunk counts. Keep the full diff available during review.

## Build on Linux

Install [Blood 0.0.22](https://github.com/anomalyco/blood#get-started), Clang 16 or newer, Make, Git and libcurl development headers (7.85+). On Debian, the libcurl package is `libcurl4-openssl-dev`. Online requests load the system `libcurl.so.4`. Optional exe.dev gateway discovery also uses the curl CLI.

From the repository root, build the CLI and try the recorded Flask plan offline.

```sh
cd blood
make build
export PATH="$PWD/bin:$PATH"
fixture=../meat/testdata/python/flask-c17f37939073
meat -plan "$fixture.plan.json" < "$fixture.diff"
```

## Review a change

Select a model and configure the provider credentials described below. Run these commands inside the repository you want to review.

```sh
meat                     # HEAD on a terminal
meat HEAD~1              # one commit
meat main...HEAD         # changes since the merge base
meat -staged             # staged changes
meat -w                  # unstaged changes
git diff | meat -json    # piped input and machine-readable output
```

For a development workflow, run `meat -staged` before committing and `git diff --staged` to inspect omitted details. The binary never applies the diff. No hooks or background jobs are installed.

## Verify

Run `make test` from this directory with Python 3 installed. The target checks and lints the Blood package, builds the CLI, runs native tests and exercises the executable against the regression corpus and simulated providers.

The test server listens on loopback with dummy keys. It exercises OpenAI Responses events and Anthropic Messages, read-only context, plan correction, previews, caching, Git sources and large-diff reassembly. The Blood tests include the original Django, Flask and pytest snapshots in `../meat/testdata/python`. No Go compiler or upstream executable is used.

## Regression contract

`testdata/upstream.jsonl` contains 179 distinct original diff and edit plan pairs captured from the pinned Go tests. Each line includes the Go test name, acceptance decision and expected reading diff. The fixture checksum is `ec7e45460c20c6685182a37f722fed35e741e2bcfc49d701e63117962ddf0131`. The suite checks 97 exact outputs and 82 rejections. It intentionally ignores the wording of error messages. 95 of the lines also hold the feedback that Go gave the model, and `testdata/prompts.jsonl` holds its prompts. Blood sends the same text.

`blood test --release` includes an in-process replay of all 179 cases. `python3 tests/regression.py` runs one process per case with named failures. Use `python3 tests/regression.py -k test_017` for a single case or set `MEAT_BINARY` to test another build. Neither suite needs provider access. The tests exclude calls where the Go splitter supplies externally computed move coordinates.

The 0.2.0 release changes the cache version so results made before the validator fixes are recomputed. Library callers using `abridge_with_model` also need to provide the `Http` service, as in `main.blood`.

`testdata/splits.jsonl` holds 45 diffs that the Go tests split, with a size limit and the exact pieces Go cut. The Blood tests require the same pieces, and check that merging them shows what the whole diff would.

## Settings and data handling

- `-model` overrides `MEAT_MODEL`. The upstream default is `gpt-5.6-sol`. Choose a model available to your account. IDs beginning with `claude-` or `anthropic/claude-` use Anthropic. Others use OpenAI Responses.
- Set `OPENAI_API_KEY` or `ANTHROPIC_API_KEY` through your environment. Optional `OPENAI_BASE_URL` and `ANTHROPIC_BASE_URL` point at a trusted provider or compatible gateway. On exe.dev the CLI checks for an attached gateway when no provider settings exist.
- Online review sends the diff and potentially additional repository text from `read_file` and `grep` to the provider. Only use trusted repositories and approved endpoints. Even piped input can use repository context when run inside a checkout. The Linux transport uses libcurl in-process with TLS verification enabled. Request bodies stay in memory. Each provider response is capped at 4 MiB.
- Results contain source code. The default cache is `~/.meat`. Set `MEAT_CACHE=''` to disable it or `-no-cache` to refresh. The Blood port has a separate cache identity from the Go implementation. Commit ids, dates and blob ids are not part of that identity, so a rebase or amend that leaves the change and message identical stays cached and shows the current ids. The code around the change may have moved on since; `-no-cache` judges it afresh.
- `-plan FILE` is a local extension. Supply JSON with `remove`, `fold` and `replace` arrays and an optional `summary`. Coordinates are one-based and inclusive. See the fixtures for examples.

## Implementation

| File | Responsibility |
| --- | --- |
| `main.blood` | CLI, Git selection, cache, JSON, pager and color |
| `volatile.blood` | Ids and dates that a rebase rewrites, for the cache |
| `plan.blood`, `structure.blood` | Source-coordinate edits, metadata checks and rendering |
| `guards.blood`, `python.blood`, `imports.blood` | Moved blocks, Python suites and imports |
| `split.blood` | Cutting an oversized diff between files, hunks or rows that can stand apart |
| `chunks.blood` | Running and merging the pieces, token counts and the public `abridge_with_model` entry point |
| `agent.blood`, `system.blood` | Model conversation, tool dispatch, repository context |
| `parallel.blood` | Running up to 8 chunks at once, slowing them together when the provider pushes back |
| `transport.blood`, `transport.c` | Bounded requests, retries and libcurl adapter |
| `prompts.blood` | Embedded upstream rubric, user prompts and tool schemas |

## Compatibility limits

Blood is pre-alpha. This port was tested against local provider simulations. Live provider access, exe.dev discovery and every Git pager configuration remain unverified. The port uses its own parsers and validation messages. Edge cases in nested Python, embedded imports and mixed line endings can differ from Go. Oversized inputs are limited to 4 MiB and 32 chunks. The public Blood API takes a model identifier rather than implementing Go's arbitrary model interface.

Ported from Bold Software's Apache-2.0 project. Original prompt text, test cases and fixtures are included under the upstream terms. See [LICENSE](../LICENSE) and the [fixture notes](../meat/testdata/python/README.md).
