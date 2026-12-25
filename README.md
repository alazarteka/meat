# meat

Abridge a code diff into a **reading diff**.

Humans need to review agent-written code in critical systems.
But models are good now. You don't need to review for style or nil-checks
or imports. You need to review concepts, algorithm choices, architecture.

So meat uses a model to reduce a diff to the important parts.
It shows you the meat.

## Install

meat is written in [Blood](https://github.com/anomalyco/blood) and tested on Linux. It should also build on macOS, but nobody has tested that yet. Install Blood 0.0.22, Clang 16 or newer, Make and Git (on Linux also libcurl), then:

```
git clone https://github.com/alazarteka/meat
cd meat/blood
make build
cp bin/meat ~/.local/bin/   # or any directory on your PATH
```

Set `OPENAI_API_KEY` or `ANTHROPIC_API_KEY`. Settings, tests and the layout of the code are in [blood/README.md](blood/README.md).

Run with `meat` to review the latest commit.
It takes git-looking parameters to pick commits to review.

It takes a while to process a commit for reading.
So I suggest you have an agent build `meat` into your devtools so that
it pre-processes it.

Very large diffs are split at file and hunk boundaries and abridged
chunk by chunk (up to a few MB), so one huge commit still produces a
single merged reading diff — it just takes proportionally longer.
