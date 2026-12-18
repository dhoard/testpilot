#!/usr/bin/env bash
# Gets jobs from Forgejo 15 or later, such as Codeberg. It needs curl and jq.
# Settings are SERVICE_URL, SERVICE_TOKEN and SERVICE_SCOPE, which is one of
# orgs/NAME, repos/OWNER/REPO, user or admin.
set -euo pipefail
: "${SERVICE_TOKEN:?set SERVICE_TOKEN to a Forgejo access token}"
url=${SERVICE_URL:?set SERVICE_URL to the address of Forgejo}
url=${url%/}
runners=$url/api/v1/${SERVICE_SCOPE:?set SERVICE_SCOPE, such as orgs/NAME}/actions/runners

header="Authorization: token $SERVICE_TOKEN"$'\n'"Content-Type: application/json"
. "$(dirname "$0")/lib.sh"

case ${1:-} in
  start)
    # The guest's start-forgejo takes this line apart.
    call -f "$runners" -d "$(jq -n --arg name "$TESTPILOT_NAME" '{name: $name, ephemeral: true}')" |
      jq -er --arg url "$url" --arg labels "${TESTPILOT_LABELS//,/ }" '"\(.id) \(.uuid) \(.token) \($url) \($labels)"' ;;
  stop)
    # Forgejo would delete a runner in the middle of a job, so ask first.
    runner=$runners/${TESTPILOT_KEY%% *}
    out=$(call -w '\n%{http_code}' "$runner")
    status=${out##*$'\n'}
    [ "$status" = 404 ] && exit 0
    [ "$status" = 200 ] || { echo "Forgejo answered $status" >&2; exit 1; }
    if [ -z "${TESTPILOT_GONE:-}" ] && jq -e '.status == "active"' <<<"${out%$'\n'*}" >/dev/null; then echo "the runner is busy" >&2; exit 1; fi
    call -f -X DELETE "$runner" ;;
  check)
    status=$(call -o /dev/null -w '%{http_code}' "$runners")
    # Forgejo says not found for a wrong name, and for Actions turned off.
    [ "$status" != 404 ] || { echo "Forgejo has no runners for $SERVICE_SCOPE. Check the name, and that Actions is turned on there" >&2; exit 1; }
    [ "$status" = 200 ] || { echo "Forgejo answered $status" >&2; exit 1; }
    echo "Forgejo lets us manage runners for $SERVICE_SCOPE." ;;
  told)
    # What Forgejo says of the task TESTPILOT_RUN_ID of TESTPILOT_REPOSITORY,
    # from the repository's list of tasks, newest first. That is a call for
    # each 50 tasks that began after it, 4 at most. Only a push, a schedule
    # or a run by hand is of the repository's own branches. A pull request
    # may come from anyone's fork.
    id=${TESTPILOT_RUN_ID:-}
    [ -n "$id" ] || exit 0
    repo=${TESTPILOT_REPOSITORY:-}
    [[ $id =~ ^[0-9]{1,18}$ && $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || { echo "there is no task $id of $repo to ask about" >&2; exit 1; }
    case $SERVICE_SCOPE in
      orgs/*) [ "$(tr '[:upper:]' '[:lower:]' <<<"${repo%%/*}")" = "$(tr '[:upper:]' '[:lower:]' <<<"${SERVICE_SCOPE#orgs/}")" ] ;;
      repos/*) [ "$(tr '[:upper:]' '[:lower:]' <<<"$repo")" = "$(tr '[:upper:]' '[:lower:]' <<<"${SERVICE_SCOPE#repos/}")" ] ;;
    esac || { echo "$repo is not in $SERVICE_SCOPE" >&2; exit 1; }
    for page in 1 2 3 4; do
      found=$(call -f "$url/api/v1/repos/$repo/actions/tasks?limit=50&page=$page" | jq -er --argjson id "$id" '
        (.workflow_runs // []) as $all | ($all | map(select(.id == $id)) | first) as $t |
        if $t then
          ($t | "JOB=\(.name // "")", "SHA=\(.head_sha // "")", "REF=\(.head_branch // "")", "EVENT_NAME=\(.event // "")",
            "TRUSTED=\(if (.event | IN("push", "schedule", "workflow_dispatch")) then "yes" else "no" end)",
            ({success: "Succeeded", failure: "Failed", cancelled: "Canceled", skipped: "Skipped"}[.status // ""] // empty | "RESULT=\(.)")
          | gsub("[\\r\\n]"; " "))
        elif ($all | length) < 50 or ($all | last | .id) < $id then "NONE"
        else "MORE" end') || exit 1
      case $found in
        NONE) break ;;
        MORE) ;;
        *) printf '%s\n' "$found"; exit 0 ;;
      esac
    done
    echo "Forgejo's list of the tasks of $repo has no task $id" >&2
    exit 1 ;;
  *) echo "usage: forgejo.sh start|stop|check|told" >&2; exit 2 ;;
esac
