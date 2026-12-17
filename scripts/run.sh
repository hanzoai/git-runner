#!/usr/bin/env bash

if [[ ! -d /data ]]; then
  mkdir -p /data
fi

cd /data

RUNNER_STATE_FILE=${RUNNER_STATE_FILE:-'.runner'}

CONFIG_ARG=""
if [[ ! -z "${CONFIG_FILE}" ]]; then
  CONFIG_ARG="--config ${CONFIG_FILE}"
fi
EXTRA_ARGS=""
if [[ ! -z "${GIT_RUNNER_LABELS}" ]]; then
  EXTRA_ARGS="${EXTRA_ARGS} --labels ${GIT_RUNNER_LABELS}"
fi
if [[ ! -z "${GIT_RUNNER_EPHEMERAL}" ]]; then
  EXTRA_ARGS="${EXTRA_ARGS} --ephemeral"
fi
if [[ ! -z "${GIT_RUNNER_OWNER}" ]]; then
  EXTRA_ARGS="${EXTRA_ARGS} --owner ${GIT_RUNNER_OWNER}"
fi
RUN_ARGS=""
if [[ ! -z "${GIT_RUNNER_ONCE}" ]]; then
  RUN_ARGS="${RUN_ARGS} --once"
fi

# The runner is its owner's, a person's or an organization's, and the credential Hanzo IAM
# issued to that owner is held by a broker, never by the runner: the steps of a job run as the
# runner and read whatever it holds. HANZO_RUNNER_BROKER names the broker (`git-runner broker`:
# the pod's other container, or on a host a process of its own under a user of its own that
# alone reads the credential file), which has HANZO_IAM_ISSUER, HANZO_IAM_ASSERTION and
# GIT_INSTANCE_URL; the runner has GIT_INSTANCE_URL and, for an organization, the owner's
# name in GIT_RUNNER_OWNER. The credential is the owner's runner credential and nothing else.
if [[ -z "${HANZO_RUNNER_BROKER}" ]]; then
  echo "HANZO_RUNNER_BROKER is not set: the runner holds no credential, and its broker presents the owner's Hanzo IAM runner credential" >&2
  exit 1
fi
if [[ -n "${HANZO_IAM_ISSUER}${HANZO_IAM_ASSERTION}" ]]; then
  echo "HANZO_RUNNER_BROKER is set beside a credential: the container that runs the job holds none" >&2
  exit 1
fi

test -f "$RUNNER_STATE_FILE" || echo "$RUNNER_STATE_FILE is missing or not a regular file"

if [[ ! -s "$RUNNER_STATE_FILE" ]]; then
  try=$((try + 1))
  success=0

  # The point of this loop is to make it simple, when running both git-runner and gitea in docker,
  # for the git-runner to wait a moment for gitea to become available before erroring out.  Within
  # the context of a single docker-compose, something similar could be done via healthchecks, but
  # this is more flexible.
  while [[ $success -eq 0 ]] && [[ $try -lt ${GIT_MAX_REG_ATTEMPTS:-10} ]]; do
    git-runner register \
      --instance "${GIT_INSTANCE_URL}" \
      --name     "${GIT_RUNNER_NAME:-`hostname`}" \
      ${CONFIG_ARG} ${EXTRA_ARGS} --no-interactive 2>&1 | tee /tmp/reg.log

    cat /tmp/reg.log | grep 'Runner registered successfully' > /dev/null
    if [[ $? -eq 0 ]]; then
      echo "SUCCESS"
      success=1
    else
      echo "Waiting to retry ..."
      sleep 5
    fi
  done
fi
exec git-runner daemon ${CONFIG_ARG} ${RUN_ARGS}
