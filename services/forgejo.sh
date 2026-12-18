#!/usr/bin/env bash
# Gets jobs from Forgejo 15 or later, such as Codeberg. It needs curl and jq.
# Settings are SERVICE_URL, SERVICE_TOKEN and SERVICE_SCOPE, which is one of
# orgs/NAME, repos/OWNER/REPO, user or admin.
set -euo pipefail
if [ "${1:-}" = setup ]; then
  . "$(dirname "$0")/lib.sh"
  setup_args "${2:-}" "a Forgejo access token"
  SERVICE_URL=${SERVICE_URL:-https://codeberg.org}
fi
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
  setup)
    [[ $SERVICE_SCOPE =~ ^(orgs/[A-Za-z0-9_.-]+|repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+|user|admin)$ ]] ||
      { echo "testpilot setup forgejo.sh takes orgs/NAME, repos/OWNER/REPO, user or admin." >&2; exit 1; }
    status=$(call -o /dev/null -w '%{http_code}' "$url/api/v1/user")
    [ "$status" != 401 ] || { echo "Forgejo at $url refused the token, which may be wrong or deleted." >&2; exit 1; }
    [ "$status" = 200 ] || { echo "Forgejo at $url answered $status, so check SERVICE_URL." >&2; exit 1; }
    case $SERVICE_SCOPE in orgs/*) need=organization ;; repos/*) need=repository ;; *) need=$SERVICE_SCOPE ;; esac
    status=$(call -o /dev/null -w '%{http_code}' "$runners")
    [ "$status" != 404 ] || { echo "Forgejo has no runners for $SERVICE_SCOPE, so check the name, and that Actions is turned on there." >&2; exit 1; }
    [ "$status" = 200 ] || { echo "Forgejo answered $status, so give the token the scope write:$need." >&2; exit 1; }
    out=$(call -w '\n%{http_code}' "$runners" -d '{"name": "testpilot-check", "ephemeral": true}') || exit 1
    status=${out##*$'\n'}
    [[ $status = 20? ]] || { echo "Forgejo answered $status when asked to make a runner, so give the token the scope write:$need." >&2; exit 1; }
    id=$(jq -r .id <<<"${out%$'\n'*}")
    call -f -o /dev/null -X DELETE "$runners/$id" 2>/dev/null ||
      { echo "Forgejo did not let the token delete the runner testpilot-check that it made to try it, so delete it under Actions, Runners, in the settings of $SERVICE_SCOPE." >&2; exit 1; }
    echo "To say how a job ended, Testpilot reads its repository's tasks, which needs the scope read:repository." >&2
    setup_done "Forgejo lets us manage runners for $SERVICE_SCOPE." "SERVICE_URL=$url" "SERVICE_TOKEN=$SERVICE_TOKEN" "SERVICE_SCOPE=$SERVICE_SCOPE" ;;
  left)
    # Runners that a crash left still have this host's name. 1,000 at most
    # are read.
    names=
    for page in {1..20}; do
      found=$(call -f "$runners?limit=50&page=$page" | jq -r --arg start "$TESTPILOT_HOST." 'length, (.[] | .name // "" | select(startswith($start) and (.[($start | length):] | test("^[^.]+-[0-9]+-[a-z0-9]+$"))))') || exit 0
      names+=$(tail -n +2 <<<"$found")$'\n'
      [ "$(head -n 1 <<<"$found")" = 50 ] || break
    done
    names=$(sed '/^$/d' <<<"$names")
    [ -n "$names" ] || exit 0
    printf '%s\n' "Forgejo still lists these runners with this host's name." \
      "Delete them under Actions, Runners, in the settings of $SERVICE_SCOPE." "$(head -n 20 <<<"$names")"
    n=$(wc -l <<<"$names")
    [ "$n" -le 20 ] || echo "and $((n - 20)) more" ;;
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
  *) echo "usage: forgejo.sh start|stop|check|setup|left|told" >&2; exit 2 ;;
esac
