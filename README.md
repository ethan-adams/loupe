# Loupe

[![ci](https://github.com/ethan-adams/loupe/actions/workflows/ci.yml/badge.svg)](https://github.com/ethan-adams/loupe/actions/workflows/ci.yml)

Loupe runs an AI agent and records every step it takes (each thought, tool call,
and result) as it happens, so you can watch a run live and replay it later. Runs
are durable: steps are committed to Postgres one at a time, and if a worker dies
mid-run, another worker picks the run up from its last committed step.

**Live demo:** [ethan-adams.github.io/loupe](https://ethan-adams.github.io/loupe/)
replays a recorded best-of-N run in the browser (a static page, no backend).

![The Loupe control room: a run's steps streaming in as the agent works](docs/control-room.png)

## Run it locally

Needs Go 1.25 or newer. The first two commands need nothing else: no model
server, no API key, no database.

```
make demo          # an agent fixes a failing test, every step printed live
make demo-resume   # a worker dies right after writing the fix; a second worker finishes the run
make test          # go test ./...
```

`make demo` uses a scripted model, so the run is the same every time: the agent
runs the tests, opens the wrong file, recovers, finds the bug (`add()` subtracts),
writes the fix, and confirms the tests pass.

### The control room (needs Docker)

```
make db-up         # Postgres on localhost:5433
make serve         # control room, GraphQL, and live stream on :8080, with 2 embedded workers
```

Open `http://localhost:8080`, click **New run**, and watch the steps stream in.
Each step is a card; errors are red; click a card for its full input and output.

- **GraphQL** at `/graphql` (playground at `/graphql/playground`): typed reads
  of runs and steps. It is an Apollo Federation subgraph, so `Run` can be
  referenced by id from a supergraph.
- **Live trace** at `GET /runs/<id>/stream`: Server-Sent Events, read in the
  browser with one `EventSource`.

You can also run the queue from the command line. Start more than one worker
and they share the queue; kill one mid-run and another reclaims its run once the
30 second lease expires.

```
make submit        # enqueue a run, prints its id
make worker        # claim and run work, streamed live (Ctrl-C to stop)
make db-down       # stop Postgres and delete its data
```

`make fix-demo` runs the same loop against real files on disk, with `run_tests`
running `python3` for real (needs Python 3).

### With a local model (needs Ollama)

These use [Ollama](https://ollama.com) with `qwen3:8b` (`ollama pull qwen3:8b`).
Nothing is metered.

```
make demo-ollama     # the fix-a-failing-test demo, driven by a real model
make code-consensus  # best of N: generate N solutions (N=5 by default), run each against hidden tests
make eval            # score the model across a suite of coding problems, flag regressions
```

**Best of N.** The model writes N solutions to a small coding problem, and every
one is executed against a hidden test suite in a separate `python3` process. On
the recorded run (`N=8`, shown in the live demo above, data in
[`docs/recordings/consensus-code-query.json`](docs/recordings/consensus-code-query.json)),
none of the eight passed every test (the best passed 7 of 10). A vote among
them could only have picked a wrong answer; running the tests shows which
candidate is best and exactly what it still misses.

![Best of N: eight code solutions stream in and are graded against a hidden test suite](docs/bestofn.gif)

**Evals.** `make eval` runs that test gate across a suite of problems and prints
a scorecard. It keeps the last 50 scorecards in `.loupe-evals.json` and flags any
task whose best pass rate dropped since the previous run. A run on `qwen3:8b`
(5 solutions per problem, fixed seeds):

```
  TASK                       BEST     PASS-RATE PASSED-ALL
  Compare version strings    9/10     90%       0/5
  Parse a query string       7/10     70%       0/5
  Parse a duration string    8/10     80%       0/5

  overall pass-rate: 80%   model: qwen3:8b
```

## Architecture

- **Run engine** (`internal/agent`): a plan, act, observe loop. A tool error is
  fed back to the model as an observation, not treated as a failed run.
- **Store** (`internal/store`): Postgres is both the queue and the step log.
  Workers claim runs with `SELECT ... FOR UPDATE SKIP LOCKED` and hold a lease
  that every committed step renews.
- **Resume**: a reclaimed run rebuilds the model's history from its stored steps
  and continues after the last one, so tools that already ran are not re-run.
- **Transport**: GraphQL for typed, low-rate reads; SSE for the high-rate step
  stream.
- **Model boundary** (`internal/model`): a small interface with a scripted model
  (tests and offline demos) and an Ollama model (plain HTTP, no SDK).

[`ARCHITECTURE.md`](ARCHITECTURE.md) has diagrams of the pieces and the run
lifecycle. [`DECISIONS.md`](DECISIONS.md) records the trade-offs behind each
choice.

## Scaling

`make up` starts a 3-node `kind` cluster with Postgres and Loupe on
`localhost:8899`, and `make loadtest` drives it with k6. On a laptop, going from
1 to 4 worker replicas raised throughput from 27 to 162 completed runs per second
and cut p95 run latency from 7.8s to 1.2s. At 8 replicas throughput did not rise
further: the single Postgres instance is the next limit. Setup, full numbers,
and that bottleneck are in [`loadtest/RESULTS.md`](loadtest/RESULTS.md).

## Tests

```
make test    # go test ./...
make vet     # go vet ./...
```

The tests cover the agent loop (including recovery from a bad tool call and the
step budget), resume after a simulated worker crash, the trace stream's live
delivery and replay, the toy and on-disk tools, answer normalization and voting,
and eval scoring and regression detection. CI runs gofmt, vet, build, the tests
with the race detector, the offline demo, and `govulncheck` on every push.

## Layout

```
cmd/loupe         the command line entry point (demo, serve, worker, submit, eval, ...)
internal/agent    the plan, act, observe loop (the run engine), resumable
internal/model    the model boundary: a scripted model and an Ollama model
internal/tools    the agent's tools: an in-memory repo and a real one on disk
internal/trace    the per-run event stream every step is published to
internal/render   turns the event stream into a live terminal view
internal/store    the run store: an interface, an in-memory and a Postgres impl
internal/worker   claims runs from the store, resumes crashed ones
internal/gql      the GraphQL federation subgraph (gqlgen) over runs and steps
internal/server   HTTP: the control room UI, GraphQL, playground, SSE stream
internal/consensus  best of N: sampling, voting, and running code against tests
internal/evals    the eval suite, scorecards, and regression check
internal/demo     wires the pieces into the runnable scenarios
deploy/           kind cluster config and Kubernetes manifests
loadtest/         the k6 script and results
docs/             the GitHub Pages demo and README images
```

## License

MIT. See [LICENSE](LICENSE).
