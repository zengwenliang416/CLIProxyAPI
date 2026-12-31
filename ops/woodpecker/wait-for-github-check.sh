#!/usr/bin/env bash
set -Eeuo pipefail

: "${CI_COMMIT_SHA:?}"
: "${GATE_API_URL:?}"
: "${GATE_REPOSITORY:?}"
: "${GATE_WORKFLOW_FILE:?}"
: "${GATE_CHECK_NAME:?}"
: "${GATE_EVENT:?}"
: "${GATE_BRANCH:?}"
: "${GATE_POLL_SECONDS:?}"
: "${GATE_APPEAR_SECONDS:?}"
: "${GATE_MAX_WAIT_SECONDS:?}"

log() {
  printf '[github-check] %s\n' "$*"
}

fail() {
  log "ERROR: $*; deployment is blocked"
  exit 1
}

[[ "${CI_COMMIT_SHA}" =~ ^[0-9a-f]{40}$ ]] || fail "CI_COMMIT_SHA must be a full Git SHA"
for seconds in "${GATE_POLL_SECONDS}" "${GATE_APPEAR_SECONDS}" "${GATE_MAX_WAIT_SECONDS}"; do
  [[ "${seconds}" =~ ^[1-9][0-9]*$ ]] || fail "wait settings must be positive integers"
done

work_dir="$(mktemp -d)"
trap 'rm -rf "${work_dir}"' EXIT
response="${work_dir}/response.json"

# GitHub serves public API responses from a shared cache for up to 60 seconds and
# ignores request cache headers, so only a unique URL returns the current state.
fetch() {
  local http_status
  http_status="$(
    curl --silent --show-error --connect-timeout 10 --max-time 20 \
      --header 'Accept: application/vnd.github+json' \
      --header 'X-GitHub-Api-Version: 2022-11-28' \
      --dump-header "${work_dir}/headers" \
      --output "${response}" --write-out '%{http_code}' \
      "${GATE_API_URL}/repos/${GATE_REPOSITORY}/actions/$1&nonce=$(date +%s)-$$-${RANDOM}"
  )" || fail "GitHub API request failed: $1"
  if [[ "${http_status}" != 200 ]]; then
    grep -i '^x-ratelimit-' "${work_dir}/headers" || true
    fail "GitHub API returned HTTP ${http_status}: $1"
  fi
}

wait_or_fail() {
  ((SECONDS + GATE_POLL_SECONDS <= GATE_MAX_WAIT_SECONDS)) ||
    fail "timed out after ${SECONDS}s: $1"
  log "$1; next poll in ${GATE_POLL_SECONDS}s"
  sleep "${GATE_POLL_SECONDS}"
}

log "waiting for ${GATE_CHECK_NAME} on ${GATE_REPOSITORY}@${CI_COMMIT_SHA}"
while true; do
  fetch "workflows/${GATE_WORKFLOW_FILE}/runs?head_sha=${CI_COMMIT_SHA}&event=${GATE_EVENT}&per_page=100"
  run="$(
    jq -er \
      --arg sha "${CI_COMMIT_SHA}" \
      --arg repo "${GATE_REPOSITORY}" \
      --arg path ".github/workflows/${GATE_WORKFLOW_FILE}" \
      --arg event "${GATE_EVENT}" \
      --arg branch "${GATE_BRANCH}" '
        [.workflow_runs | if type == "array" then .[] else error("workflow_runs is not an array") end
          | select(.head_sha == $sha
              and .repository.full_name == $repo
              and .head_repository.full_name == $repo
              and .path == $path
              and .event == $event
              and .head_branch == $branch)]
        | sort_by(.run_started_at, .id) | last
        | if . == null then "missing" else "\(.id) \(.run_attempt) \(.status)" end
      ' "${response}"
  )" || fail "GitHub API returned an unexpected workflow run list"

  if [[ "${run}" == missing ]]; then
    ((SECONDS < GATE_APPEAR_SECONDS)) || fail "no matching workflow run found after ${SECONDS}s"
    wait_or_fail "no matching workflow run yet"
    continue
  fi

  read -r run_id run_attempt run_status <<<"${run}"
  if [[ "${run_status}" != completed ]]; then
    wait_or_fail "run ${run_id} attempt ${run_attempt} is ${run_status}"
    continue
  fi

  fetch "runs/${run_id}/attempts/${run_attempt}/jobs?per_page=100"
  job="$(
    jq -er \
      --arg sha "${CI_COMMIT_SHA}" \
      --arg name "${GATE_CHECK_NAME}" \
      --argjson run_id "${run_id}" '
        [.jobs | if type == "array" then .[] else error("jobs is not an array") end
          | select(.name == $name and .head_sha == $sha and .run_id == $run_id)]
        | if length == 0 then "missing none"
          elif length == 1 then .[0] | "\(.status) \(.conclusion)"
          else error("more than one matching job") end
      ' "${response}"
  )" || fail "GitHub API returned an unexpected job list"

  case "${job}" in
    "completed success")
      log "${GATE_CHECK_NAME} passed: https://github.com/${GATE_REPOSITORY}/actions/runs/${run_id}/attempts/${run_attempt}"
      exit 0
      ;;
    "completed "*) fail "${GATE_CHECK_NAME} concluded as ${job#completed }" ;;
    "missing none") fail "run ${run_id} has no ${GATE_CHECK_NAME} job" ;;
    *) wait_or_fail "${GATE_CHECK_NAME} is ${job%% *}" ;;
  esac
done
