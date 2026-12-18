# Hanzo Git Runner — `github.com/hanzoai/git-runner`

The agent that executes Actions jobs for `git.hanzo.ai`. A fork of Gitea's
`act_runner`, which is itself a daemon wrapped around a vendored `nektos/act`
(here `act/`, our fork of it) that runs a workflow's steps in containers.

## Shape

- `main.go` → `internal/app/cmd` — two commands that matter: `register` (as the
  owner's Hanzo IAM runner credential, make this runner, write `.runner`, which holds no secret) and `daemon` (declare,
  then poll).
- `internal/app/poll` — one poller; asks for work, hands each task to
  `internal/app/run`, bounded by `runner.capacity`.
- `internal/app/run` — turns a task into an `act` workflow and runs it.
- `internal/pkg/report` — streams the job's log and step state back.
- `internal/pkg/client` — the forge protocol. See below.
- `act/` — the vendored executor. Everything above talks to it; it does not
  talk back to the forge.

## The forge protocol

Five operations under `/v1/runner` on the forge — `register`, `declare`, `task`,
`state`, `log` — spoken as ZAP, the house wire. This is not JSON over HTTP with
a house-shaped URL: it is `zip.Call`, the op-call plane, so the body carries the
same bytes both ends hold in memory.

The forge paths the runner names are `/v1/runner/<operation>` and zip's own
`/.well-known/zip/op/<name>` for its traffic, and `/v1/artifact/` for a job's
(`ACTIONS_RESULTS_URL` is the bare forge origin — see artifacts, below). None of
them carries an `/api` segment.

- **The address IS the operation, and the name is derived, not spelled.** The
  forge registers `POST /v1/runner/<name>`; zip derives `post_runner_<name>`
  from it (the leading version segment drops out, so `/v1/` costs nothing in the
  name) and the client calls that. `TestOpNames` pins the client's five literals
  against `zip.ID`, so the two cannot drift.
- The messages are `github.com/hanzoai/git/modules/actions/runner`, a nested
  module inside the forge whose `require` block is empty. It is the ONE
  definition of the protocol: the forge's handlers declare these very types.
  Requiring the whole forge module instead does not work — it pins
  `go.yaml.in/yaml/v4` forward with a `replace` that a dependent does not
  inherit, and `actionlint` then fails to compile.
- **Two rules govern every field on this wire, and both were measured.** A `map`
  is REFUSED at encode ("map cannot cross the plane"), so name/value data
  travels as `[]Pair`. A `time.Time` is accepted and then arrives as the ZERO
  time with no error at all — every field of `time.Time` is unexported, and the
  encoder skips those — so every timestamp is an `int64` of unix NANOSECONDS.
  Nanoseconds because the stored log format keeps 100ns ticks.
- The credential is an embedded `forge.Credential` on the four authenticated
  inputs, declared once and serving both faces: HTTP headers over REST, ordinary
  arguments over the call plane. `client.Forge` stamps it, so no caller carries
  it. `register` is the one operation without one, and it doubles as the
  reachability check — there is no ping.
- A refusal arrives as the `*zip.HTTPError` the forge returned, status intact,
  so a caller branches on a value. A transport failure arrives as text (zip
  formats it), so the client's `wire` keeps each op's last transport error as
  fasthttp gave it, and `unsent` reads from its type (`*net.DNSError`, a dial
  `*net.OpError`, `fasthttp.ErrDialTimeout`) whether the request ever left the
  host. `Declare` is sent again while it never did — six tries, 2 to 10 s apart —
  because a daemon that fails to declare exits and a pod's network may not answer
  at its first moment; any answer, and any failure after the request was sent,
  returns at once.
- `client.take` copies every string and `[]byte` out of a reply. **This is not
  belt-and-braces.** ZAP reads text zero-copy (`zap.Object.Text` is an
  `unsafe.String` over the message) and `zip.Call` returns the response to
  fasthttp's pool as it returns, so a reply's strings point at memory the next
  call overwrites. Measured on this wire: a token registered as `runner-secret`
  read back `1.2.3r-secret` one call later, the version string of the call in
  between laid over its first five bytes, and the forge answered 401 to a runner
  that was registered. `TestOwn` pins it. When zip copies on decode, delete this.
- `client.dial` registers its own transport scheme (`forge`) rather than taking
  `http`/`https`: registering a scheme REPLACES what is under that name, and
  zip's built-in entries carry a Serve half this one does not. It exists because
  a `zip.Call` cannot be cancelled once it is on the wire — a context deadline
  fails it before the first byte and never after — so the wait for an answer has
  to be a ceiling on the transport. That ceiling is `runner.fetch_timeout`, and
  it now bounds every call, not only the one that asks for a job. A pod has no
  config file, so `RUNNER_FETCH_TIMEOUT`, `RUNNER_FETCH_INTERVAL` and
  `RUNNER_FETCH_INTERVAL_MAX` (Go durations) set the three from the environment.
  A forge that answers `task` after the timeout has already assigned the task the
  runner then never hears of: the task stays running with no log until the
  forge's zombie sweep, which is how a loaded forge loses jobs.
- **There is no long poll and there never was.** `task` answers immediately,
  always. `TaskIn.Queue` is the queue version this runner last saw; a forge
  whose version still matches has queued nothing and answers without opening the
  assignment transaction. Cadence belongs to the poller (`fetch_interval`,
  jitter, capped backoff). A `TaskOut` with a nil `Task` is an idle forge; an
  error is an error. Those were once the same thing, and a forge answering in
  six seconds against a five second wait was therefore indistinguishable from an
  idle one in every log line and every metric — while resetting the error
  counter that would have raised the alarm. `TestPoller_TimeoutIsAnError`.
- `Task.Context` is a struct, not a map. It has to be — a map is refused — and
  it should be: as a map, the forge sent `git_runtime_token` while the runner
  read `gitea_runtime_token` and silently fell back to the task token, so
  `ACTIONS_RUNTIME_TOKEN` was the wrong secret and the mask covered nothing.
  A field is a compile error; a key is a shrug.
- **The forge and this fleet share the wire, so they are deployed together.**
  Neither side negotiates a version and there is no shim: a protocol change
  lands in both repos or in neither, and a rollout takes the forge first and the
  runners second. In the gap a runner's operations fail, the poller backs off,
  and jobs queue on the forge until the fleet catches up.
- `.runner` holds `uuid` and no secret. A `.runner` written before the forge went
  to IAM-only carries a `token` nothing reads and a `uuid` of a row the forge no
  longer serves: delete it and register again with the owner's credential.
- The credential of every call is `Authorization: Bearer <the owner's access token>`: the
  token IAM's runner-credential exchange marked (`hanzo_runner`, for the forge's own client,
  scope `runner`) and that the broker exchanges from the runner credential IAM issued to that
  owner (`HANZO_IAM_ASSERTION`, a file, RFC 7523), kept until a minute before it expires
  (`client.Account`). A token that only asked for the scope is no runner's: the forge reads the
  marker, not the scope. A runner is its owner's, a person's or an organization's
  (`register --owner`), serves that owner's repositories only and bills to that owner; no shared
  or `admin`-organization account is a runner. A step of a job runs as the runner and can read
  whatever the runner's process holds, so the runner holds no credential, in a pod or on a host:
  `git-runner broker` (`internal/pkg/broker`) does, and presents the owner's token on each call.
  A pod's broker is the pod's other container; it admits the five operations of the runner
  protocol, one registration (forced ephemeral and for the job in `HANZO_RUNNER_JOB`, whatever
  the caller sends) and every other operation only with the handle that registration returned.
  A host's (`broker --host`) is a process of its own under a user of its own, the only one that
  reads the credential file: `client.HostAccountFromEnv` refuses to start unless the file is a plain
  file, not a link, owned by the broker's user, with `mode&0o077 == 0` (`internal/pkg/custody`: the
  opened file is the one checked), and checks again before each exchange, so a file made readable
  later is not sent (a pod's `AccountFromEnv` reads a mounted secret as it is); it holds one runner, the host's, as it is: for `GIT_RUNNER_OWNER`,
  under the name `GIT_RUNNER_NAME` (the host's name when unset), with the labels of
  `GIT_RUNNER_LABELS` on every registration and declaration, one registration and no handle but
  that one. The handle is kept in `HANZO_RUNNER_BROKER_STATE` (required; a file in a directory of
  the broker user's alone, made at start), so a restarted broker still refuses a registration; with
  the file empty it forwards one registration and nothing else, and adopts no handle Factory
  accepts. The file and its
  directory must be owned by the broker's user, plain (a link is refused), with no write for group
  or other, or the broker does not start; the file is written through a new temporary file
  (`O_EXCL|O_NOFOLLOW`) and renamed. The name is forced like the owner and the labels, so a step
  cannot register a runner of a name of its own. The forge hands no runner to a registration that
  names it without presenting its handle (`x-runner-uuid`), and a host's broker forwards none on a
  registration (the header is dropped): a name the forge already holds is a 409 through a host's
  broker, so a host whose runner is to be made again has it deleted at the forge first. The steps run as the runner's user, so they can ask the broker what the runner can and no
  more: they take the jobs the host's labels select and make no runner of their own.
  The runner reaches either with `HANZO_RUNNER_BROKER` (`client.TokensFromEnv`, `client.New`
  dials it), the daemon refuses to start without it, and it still tells jobs the forge's own
  address. The forge accepts the credential on the runner protocol only, and offers a fork pull
  request's job to an ephemeral runner only. The runner credential's life is one job's: IAM
  mints it per job with an expiry no later than the job's deadline.

## Artifacts belong to the JavaScript, not to us

The runner does not implement artifact upload; it only tells a job where to
send it, and the two protocols place that differently:

- `ACTIONS_RUNTIME_URL` — `actions/upload-artifact@v3` and its download
  counterpart concatenate `_apis/pipelines/…` onto this value verbatim, so the
  whole base is ours. It is `<forge>/v1/artifact/`, and the trailing slash is
  part of the contract.
- `ACTIONS_RESULTS_URL` — `@actions/artifact` v2 (upload-artifact@v4+) reduces
  this to `new URL(…).origin` and appends its own
  `twirp/github.actions.results.api.v1.ArtifactService/…`, so nothing about
  that path is ours to place.
- That same library throws `GHESNotSupportedError` unless the host is
  `github.com`, `*.ghe.com` or `*.localhost`. On `git.hanzo.ai` every v4 step
  therefore fails before opening a connection. Workflows that need artifacts
  pin `@v3`.

## Working here

- `make help` lists the development targets.
- `make fmt` formats `.go` files, `make lint-go` lints them, `make tidy` after
  any `go.mod` change.
- One test: `go test -run '^TestName$' ./modulepath/`.
- A new `.go` file carries the current year in its copyright header.
- No trailing whitespace in edited files.
- Preserve existing code comments; do not remove or rewrite one that is still
  relevant.
- `go test ./internal/...` is fast and covers the poller, the reporter, workflow
  generation and the wire itself: `internal/pkg/client` stands a real `zip.App`
  up on a socket and exercises all five operations against it, so an encode that
  refuses or a value that does not survive the wire fails here rather than in
  production. `internal/pkg/client/mocks` is a hand-written testify double —
  every operation has the same shape, so `answer` does the work once.
- Do not add a second way to reach the forge. `client.Client` is the interface;
  everything goes through it.

### Conventions inherited from upstream act_runner

- Never force-push, amend, or squash unless asked. Use new commits and normal
  push for pull request updates.
- Include authorship attribution in issue and pull request comments.
- Commit attribution is set by the git hook; don't add co-author trailers.
