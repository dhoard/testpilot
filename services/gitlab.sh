#!/usr/bin/env bash
# Gets jobs from GitLab, at gitlab.com or a server of your own. It needs curl
# and jq.
# Settings are SERVICE_URL, SERVICE_TOKEN and SERVICE_SCOPE, which is one of
# groups/ID, projects/ID or instance.
set -euo pipefail
: "${SERVICE_TOKEN:?set SERVICE_TOKEN to a GitLab access token}"
url=${SERVICE_URL:-https://gitlab.com}
url=${url%/}
api=$url/api/v4
scope=${SERVICE_SCOPE:?set SERVICE_SCOPE, such as groups/ID}
case $scope in
  groups/*) owner=(-d runner_type=group_type -d "group_id=${scope#*/}") ;;
  projects/*) owner=(-d runner_type=project_type -d "project_id=${scope#*/}") ;;
  instance) owner=(-d runner_type=instance_type) ;;
  *) echo "SERVICE_SCOPE must be groups/ID, projects/ID or instance" >&2; exit 2 ;;
esac

header="PRIVATE-TOKEN: $SERVICE_TOKEN"
. "$(dirname "$0")/lib.sh"
create() { call -f "$api/user/runners" "${owner[@]}" "$@"; }

case ${1:-} in
  start)
    # The guest's start-gitlab takes this line apart.
    create -d run_untagged=false --data-urlencode "description=$TESTPILOT_NAME" --data-urlencode "tag_list=$TESTPILOT_LABELS" |
      jq -er --arg url "$url" '"\(.id) \(.token) \($url)"' ;;
  stop)
    runner=$api/runners/${TESTPILOT_KEY%% *}
    # GitLab would delete a runner in the middle of a job. So pause it, which
    # keeps new jobs away, and give a request already on its way time to land.
    # Whatever the runner says about itself after that stays true.
    status=$(call -o /dev/null -w '%{http_code}' -X PUT -d paused=true "$runner")
    [ "$status" = 404 ] && exit 0
    [ "$status" = 200 ] || { echo "GitLab answered $status" >&2; exit 1; }
    if [ -z "${TESTPILOT_GONE:-}" ]; then
      sleep 3
      state=$(call -f "$runner" | jq -er .job_execution_status)
      [ "$state" = idle ] || { echo "the runner is busy" >&2; exit 1; }
    fi
    call -f -X DELETE "$runner" ;;
  check)
    # Making a runner and deleting it needs no more permission than the rest.
    id=$(create -d paused=true | jq -er .id)
    call -f -X DELETE "$api/runners/$id"
    echo "GitLab lets us manage runners for $scope." ;;
  told)
    # What GitLab says of the job TESTPILOT_RUN_ID of the project
    # TESTPILOT_REPOSITORY, and whether its branch or tag is protected, as
    # GitLab keeps the caches of those apart. That needs read_api.
    id=${TESTPILOT_RUN_ID:-}
    [ -n "$id" ] || exit 0
    repo=${TESTPILOT_REPOSITORY:-}
    [[ $id =~ ^[0-9]{1,18}$ && $repo =~ ^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+){1,20}$ ]] || { echo "there is no job $id of $repo to ask about" >&2; exit 1; }
    project=$api/projects/$(jq -rn --arg p "$repo" '$p | @uri')
    job=$(call -f "$project/jobs/$id")
    ref=$(jq -r '.ref // ""' <<<"$job")
    kind=repository/branches
    [ "$(jq -r '.tag // false' <<<"$job")" != true ] || kind=protected_tags
    protected=no
    if [ -n "$ref" ] && out=$(call -f "$project/$kind/$(jq -rn --arg r "$ref" '$r | @uri')"); then
      [ "$kind" = protected_tags ] || [ "$(jq -r '.protected' <<<"$out")" = true ] && protected=yes
    fi
    jq -r --arg trusted "$protected" '"JOB=\(.name // "")", "SHA=\(.commit.id // "")", "REF=\(.ref // "")",
      "EVENT_NAME=\(.pipeline.source // "")", "TRUSTED=\($trusted)",
      ({success: "Succeeded", failed: "Failed", canceled: "Canceled", skipped: "Skipped"}[.status // ""] // empty | "RESULT=\(.)")
      | gsub("[\\r\\n]"; " ")' <<<"$job" ;;
  *) echo "usage: gitlab.sh start|stop|check|told" >&2; exit 2 ;;
esac
