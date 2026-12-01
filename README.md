# Loupe

[![ci](https://github.com/ethan-adams/loupe/actions/workflows/ci.yml/badge.svg)](https://github.com/ethan-adams/loupe/actions/workflows/ci.yml)

Loupe runs an AI agent and saves every step it takes while it runs, so you can
watch it live in the browser or replay it later. If the worker running an agent
dies halfway through, another worker picks the run back up from the last step
that got saved.

Live demo (a recorded run, no backend needed):
[ethan-adams.github.io/loupe](https://ethan-adams.github.io/loupe/)

![The Loupe control room: a run's steps streaming in as the agent works](docs/control-room.png)

## Why I built this

A lot of my work this year has been harness engineering, getting agents to write
real production code safely. The thing that kept bugging me is that an agent
basically works behind a curtain. You give it a task, it goes off and thinks,
calls tools, gets things wrong, retries, and then you get a final answer. You
don't really see what happened in between, and if the process dies, all of that
is gone.

So Loupe is me pulling the curtain back. Every thought, tool call and result gets
written to Postgres as it happens. A run becomes something you can watch, replay
and pick back up, instead of a black box.

## What I was trying to learn

The systems side, mostly. Durable queues, leases, resuming work after a crash. I
wanted to build those pieces myself in Go, small enough that you can read the
whole thing, and then load test it to see where it breaks. It turns out one
Postgres instance is the ceiling: throughput went from 27 to 162 runs a second as
I added workers, then flattened out at 8 workers.

GraphQL federation. The read API is a federation subgraph, which is the same
pattern we use at work, and I wanted to build one from scratch instead of only
consuming one. The live step stream skips GraphQL and uses Server-Sent Events,
because pushing a fast stream through GraphQL didn't buy anything.

Evals. The best-of-N mode has a local model write N solutions to a coding problem
and runs every one against hidden tests. On the recorded run, none of the 8
solutions passed every test. If I'd just had them vote, it would have picked a
wrong answer. Running the tests at least tells you which one is closest and
exactly what it still gets wrong. That changed how I think about evals: run the
thing, don't ask the model whether it's right.

I also found a bug of my own while cleaning this up. A worker that stalled past
its lease could wake up later and mark another worker's run as failed. Every
claim now bumps a fence number, writes with an old fence get rejected, and
there's a Postgres test that fails if that bug ever comes back.

## Run it locally

You need Go 1.25 or newer. The first commands don't need a model, an API key, or
a database.

```
make demo          # an agent fixes a failing test, every step printed live
make demo-resume   # a worker dies right after writing the fix, a second worker finishes the run
make test          # go test ./...
```

`make demo` uses a scripted model so the run is the same every time. The agent
runs the tests, opens the wrong file, recovers, finds the bug (`add()` subtracts),
fixes it, and confirms the tests pass.

### The control room (needs Docker)

```
make db-up         # Postgres on localhost:5433
make serve         # control room, GraphQL, and live stream on 127.0.0.1:8080, with 2 workers
```

Open `http://127.0.0.1:8080`, click **New run**, and watch the steps come in.
Errors show up red, and you can click any step to see its full input and output.

You can also run the queue from the command line. Start a few workers and they
share the queue. Kill one mid run and another one reclaims it once the 30 second
lease runs out.

```
make submit        # enqueue a run, prints its id
make worker        # claim runs and stream them live (Ctrl-C to stop)
make db-down       # stop Postgres and delete its data
```

`make fix-demo` runs the same loop against real files on disk, with `run_tests`
actually running `python3`.

### With a local model (needs Ollama)

These use [Ollama](https://ollama.com) with `qwen3:8b` (`ollama pull qwen3:8b`),
so nothing costs money.

```
make demo-ollama     # the fix-a-failing-test demo, with a real model
make code-consensus  # best of N: N solutions (5 by default), each run against hidden tests
make eval            # score the model across a set of coding problems and flag regressions
```

These run Python the model wrote, so read the security section below first.

`make eval` prints a scorecard like this one (qwen3:8b, 5 solutions per problem,
fixed seeds), keeps the last 50 scorecards, and flags any task that got worse
since the last run:

```
  TASK                       BEST     PASS-RATE PASSED-ALL
  Compare version strings    9/10     90%       0/5
  Parse a query string       7/10     70%       0/5
  Parse a duration string    8/10     80%       0/5

  overall pass-rate: 80%   model: qwen3:8b
```

![Best of N: eight code solutions stream in and get graded against a hidden test suite](docs/bestofn.gif)

## How it works

The run engine (`internal/agent`) is a plan, act, observe loop. If a tool errors,
the error goes back to the model as something it observed, and the run keeps
going.

Postgres is both the queue and the step log (`internal/store`). Workers claim
runs with `SELECT ... FOR UPDATE SKIP LOCKED` and hold a lease. Every saved step
renews the lease, so there's no separate heartbeat. If a worker stops making
progress, its lease expires and someone else takes over.

When a run gets reclaimed, the new worker rebuilds the model's history from the
saved steps and keeps going after the last one. Tools that already ran don't run
again. One catch: a tool that ran right before a crash, but whose result never
got saved, can run twice. So tools need to be safe to repeat.

The model sits behind a small interface (`internal/model`) with two versions, a
scripted one for tests and demos, and an Ollama one that's plain HTTP.

[ARCHITECTURE.md](ARCHITECTURE.md) has diagrams of the pieces and how a run moves
through them. [DECISIONS.md](DECISIONS.md) has the tradeoffs behind each choice.
Load test setup and numbers are in [loadtest/RESULTS.md](loadtest/RESULTS.md)
(`make up` starts a 3 node kind cluster, `make loadtest` drives it with k6).

## Security

This is a local dev tool for one person on their own machine.

There's no login. Anyone who can reach `loupe serve` can read every run and start
new ones, so it only listens on `127.0.0.1` by default. Don't expose it without
putting auth in front of it. It does cap request sizes, GraphQL query complexity,
open streams and connection time, but those keep one client from hogging the
process. They're not access control. It only answers requests addressed to
`localhost` or an IP address, so a web page can't reach it by pointing its own
domain at your machine. Use `--allow-host` if you serve it under another name.
`make db-up` and `make up` publish their ports on `127.0.0.1` only.

Some commands run Python the model wrote. That code runs in its own directory with
no inherited environment variables, hard limits on CPU time, file size, open files
and processes, a timeout, capped output, and no terminal. On macOS, and on Linux
with bubblewrap installed, it also can't use the network, write outside its
directory, read your home directory, or signal other processes. Linux without
bubblewrap only cuts off the network and hides other processes, where the kernel
allows it. That's still not a real sandbox. The code runs as you and can read
files outside your home directory. The commands print which isolation applied.
The server's own runs use a fake in-memory repo and never execute model code.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Tests

```
make test      # go test ./...  (the Postgres store tests skip without a database)
make db-up
make test-db   # everything with the race detector, including the Postgres store tests
```

The same store tests run against the in-memory store and real Postgres. They
cover claiming, lease renewal, reclaiming after a lease expires, fencing off
stale workers, and lots of workers claiming at once. Other tests cover the agent
loop, resuming after a crash, the limits on model-written code, the HTTP limits,
and eval scoring.

CI runs gofmt, vet, the build, the tests with the race detector against a real
Postgres, the offline demo, govulncheck, and a gitleaks scan of the whole git
history. CodeQL and Dependabot run too.

## Layout

```
cmd/loupe           the CLI (demo, serve, worker, submit, eval, ...)
internal/agent      the plan, act, observe loop
internal/model      a scripted model and an Ollama model
internal/tools      the agent's tools: a fake in-memory repo and a real one on disk
internal/trace      the per-run event stream every step gets published to
internal/render     the live terminal view
internal/store      the run store: an interface, plus in-memory and Postgres versions
internal/worker     claims runs and resumes crashed ones
internal/gql        the GraphQL federation subgraph
internal/server     HTTP: the control room, GraphQL, and the live stream
internal/consensus  best of N: sampling, voting, and running code against tests
internal/pyexec     runs model-written Python with limits
internal/evals      the eval suite, scorecards, and regression check
internal/demo       wires everything into the runnable demos
deploy/             kind cluster config and Kubernetes manifests
loadtest/           the k6 script and results
docs/               the GitHub Pages demo and README images
```

## License

MIT. See [LICENSE](LICENSE).
