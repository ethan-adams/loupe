# Loupe

[![ci](https://github.com/ethan-adams/loupe/actions/workflows/ci.yml/badge.svg)](https://github.com/ethan-adams/loupe/actions/workflows/ci.yml)

Loupe runs an AI agent and records every step it takes (each thought, tool call,
and result) as it happens, so you can watch a run live and replay it later. Runs
are durable: steps are committed to Postgres one at a time, and if a worker dies
mid-run, another worker picks the run up from its last committed step.

Why: an agent normally works behind a curtain. It thinks, calls tools, makes
mistakes, retries, and hands you a final answer, and you never see what happened
in between. Loupe removes the curtain.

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
make serve         # control room, GraphQL, and live stream on 127.0.0.1:8080, with 2 embedded workers
```

Open `http://127.0.0.1:8080`, click **New run**, and watch the steps stream in.
Each step is a card; errors are red; click a card for its full input and output.
The server has no authentication, so it listens on localhost only unless you pass
`--addr` (see [Security](#security)).

- **GraphQL** at `/graphql` (playground at `/graphql/playground`): typed reads
  of runs and steps. It is an Apollo Federation subgraph, so `Run` can be
  referenced by id from a supergraph.
- **Live trace** at `GET /runs/<id>/stream`: Server-Sent Events, read in the
  browser with one `EventSource`.

You can also run the queue from the command line. Start more than one worker
and they share the queue; kill one mid-run and another reclaims its run once the
30 second lease expires. Each claim carries a fencing token, so a worker that
stalls past its lease and wakes up later cannot write over the new owner's work.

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

These commands run Python the model wrote. See [Security](#security) for what
contains it and what does not.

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
  that every committed step renews. Every claim bumps a fence, and writes with
  an old fence are rejected.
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

## Security

Loupe is a local development tool, built for one developer on their own machine.

- **No authentication.** Anyone who can reach `loupe serve` can read every run
  and start new ones, so it binds to `127.0.0.1` by default. Do not expose it
  beyond localhost without authentication in front of it (a reverse proxy with
  auth, or a private network). It does cap request and task size, GraphQL query
  complexity, open streams, and connection time, and it sends no CORS headers.
  Those limits keep one client from exhausting the process; they are not access
  control.
- **Model-written code runs on your machine.** `code-consensus`, `eval`, and
  `fix-demo --model ollama` execute Python the model wrote. Each run goes
  through `internal/pyexec`: its own directory, no inherited environment
  variables, hard limits on CPU time, file size, open files, and new processes
  (and memory on Linux), a timeout, and capped output. Network access and writes
  outside the run's directory are blocked with `sandbox-exec` on macOS, and the
  network with an unprivileged namespace on Linux where the kernel allows it.
  The commands print which of these applied. **This is not a sandbox:** the code
  runs as your user and can read your files. The server's own runs use an
  in-memory toy repo and do not execute model-written code.

To report a vulnerability, see [`SECURITY.md`](SECURITY.md).

## Tests

```
make test      # go test ./...  (the Postgres store tests skip without a database)
make db-up
make test-db   # every test with the race detector, including the Postgres store tests
```

The tests cover the agent loop (including recovery from a bad tool call and the
step budget), resume after a simulated worker crash, a store conformance suite
run against both the in-memory store and real Postgres (exclusive claims, lease
renewal, reclaim after expiry, stale workers fenced off, concurrent claimers),
each containment limit in `pyexec`, the HTTP limits, the trace hub's eviction,
the on-disk tools, answer normalization and voting, and eval scoring.

CI runs gofmt, vet, build, the tests with the race detector against a Postgres
service, the offline demo, `govulncheck`, and a gitleaks scan of the full
history. CodeQL scans the Go code and the workflows, and Dependabot proposes
updates to Go modules, Actions, and the Docker base images weekly.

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
internal/pyexec   runs model-written Python with limits and isolation
internal/evals    the eval suite, scorecards, and regression check
internal/demo     wires the pieces into the runnable scenarios
deploy/           kind cluster config and Kubernetes manifests
loadtest/         the k6 script and results
docs/             the GitHub Pages demo and README images
```

## License

MIT. See [LICENSE](LICENSE).
