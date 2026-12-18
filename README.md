# git-runner

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/git-runner&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/git-runner&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/git-runner&ref=main&action=deploy)

The Hanzo Git Actions runner — executes `.hanzo/workflows` jobs for
git.hanzo.ai. Our fork of the upstream act-runner lineage: module
`github.com/hanzoai/git-runner`, binary `git-runner`, env contract `GIT_*`
(`GIT_INSTANCE_URL`, `GIT_RUNNER_NAME`, `GIT_RUNNER_LABELS`) and the runner's
owner's Hanzo IAM runner credential, held where no job step can read it. A runner is its
owner's, a person's or an organization's (`GIT_RUNNER_OWNER` names the organization; the
credential's own person otherwise); it serves that owner's repositories and its jobs bill to
that owner. In a pod two containers share the loopback: `git-runner broker` mounts the
credential (`HANZO_IAM_ISSUER`, `HANZO_IAM_ASSERTION`, the file it is in), exchanges it at
IAM, and serves the runner protocol on `127.0.0.1:8099` for the one job the pod was started
for (`HANZO_RUNNER_JOB`); the runner, and the steps that run beside it, hold no credential
and reach the forge through it (`HANZO_RUNNER_BROKER=http://127.0.0.1:8099`, with
`GIT_INSTANCE_URL` still the forge's own address, which is what jobs are told). A host is the
same shape: `git-runner broker --host` runs as a user of its own, the only one that reads the
credential file (it does not start unless that file is a plain file, not a link, owned by the broker's
user, with no permission for group or other, and it checks again before each exchange), and holds one runner, the host's (not ephemeral, for the
owner in `GIT_RUNNER_OWNER`, under the name in `GIT_RUNNER_NAME`, with the labels in
`GIT_RUNNER_LABELS`): it keeps that runner's handle in `HANZO_RUNNER_BROKER_STATE`, a file in a
directory of its own user's (owned by it, no write for group or other, or the broker does not start),
so a broker that restarted still refuses a second registration, any handle but that runner's, and a
declaration of other labels, and a step cannot make a runner of its own; with the file empty it forwards one registration and
nothing else, and takes no handle Factory accepts as its runner's. A host whose runner is to be made again has it
deleted at the forge, the file removed, and the broker restarted. The daemon and the steps of its jobs hold no credential; they can ask the
broker what the host's runner can, and no more, so a host serves one trust level (a deploy has
labels, and a host, of its own).
The daemon refuses to start without `HANZO_RUNNER_BROKER`. `HANZO_IAM_AUDIENCE` defaults to
`hanzo-git`. The forge keeps no secret for a runner: every call carries the owner's access
token.

Image: `ghcr.io/hanzoai/git-runner` (dind variant, s6 init) — built by
`.hanzo/workflows/release.yml` on the runners themselves. Deployed by
`universe/infra/k8s/git-runner/statefulset.yaml`.
