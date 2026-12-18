#!/usr/bin/env bash
# Gets jobs from GitLab, at gitlab.com or a server of your own. It needs curl
# and jq.
# Settings are SERVICE_URL, SERVICE_TOKEN and SERVICE_SCOPE, which is one of
# groups/ID, projects/ID or instance.
set -euo pipefail
[ "${1:-}" != setup ] || { . "$(dirname "$0")/lib.sh"; setup_args "${2:-}" "a GitLab access token with the scopes create_runner, manage_runner and read_api"; }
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

# unmake deletes a runner that check or setup made, which it is given as
# GitLab gave it. A token that may make runners and not delete them fails
# here, and the runner is then deleted by its own token, so that none is
# left paused at GitLab. One that stays is named.
unmake() {
  local id token
  id=$(jq -r '.id // ""' <<<"$1") token=$(jq -r '.token // ""' <<<"$1")
  call -f -o /dev/null -X DELETE "$api/runners/$id" 2>/dev/null && return
  if [ -n "$token" ] && [ "$(call -o /dev/null -w '%{http_code}' -X DELETE -F "token=<"<(printf %s "$token") "$api/runners")" = 204 ]; then
    echo "GitLab did not let the token delete a runner, so it needs the scope manage_runner, and its owner must be an owner of $scope." >&2
  else
    echo "GitLab did not let the token delete the runner $id that it made to try it, so delete it under Runners, in the CI/CD settings of $scope." >&2
  fi
  return 1
}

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
    made=$(create -d paused=true)
    unmake "$made"
    echo "GitLab lets us manage runners for $scope." ;;
  setup)
    # Each answer that GitLab can give is told apart, so that a person
    # learns which of the token, the scope and the role is wrong.
    status=$(call -o /dev/null -w '%{http_code}' "$api/personal_access_tokens/self")
    [ "$status" != 401 ] || { echo "GitLab at $url refused the token, which may be wrong, revoked or expired." >&2; exit 1; }
    if [ "$status" = 200 ]; then
      scopes=$(call -f "$api/personal_access_tokens/self" | jq -r '.scopes | join(" ")')
      for need in create_runner manage_runner; do
        [[ " $scopes " =~ " $need " || " $scopes " =~ " api " ]] || { echo "The token needs the scope $need, and has $scopes." >&2; exit 1; }
      done
      # A GitLab under a path of its host, such as https://example.com/gitlab,
      # takes manage_runner for nothing, and answers 403 to a runner paused
      # or deleted by it. It allows that scope where a request's path begins
      # with /api/v4/runners/, which no path does there. So the token needs
      # api there.
      # https://gitlab.com/gitlab-org/gitlab/-/blob/master/lib/api/ci/runners.rb
      case ${url#*://} in */*)
        [[ " $scopes " =~ " api " ]] || { echo "A GitLab under a path of its host, as $url is, takes the scope manage_runner for nothing, so the token needs the scope api there, and has $scopes." >&2; exit 1; } ;;
      esac
      [[ " $scopes " =~ " read_api " || " $scopes " =~ " api " ]] ||
        echo "Without the scope read_api, a job shows no result, KEEP_FAILED keeps no machine, and every job counts as one of an unprotected branch for its cache." >&2
    fi
    [ "$scope" = instance ] || [ "$(call -o /dev/null -w '%{http_code}' "$api/$scope")" = 200 ] ||
      { echo "GitLab shows this token no $scope, so check the ID on its page." >&2; exit 1; }
    out=$(call -w '\n%{http_code}' "$api/user/runners" "${owner[@]}" -d paused=true) || exit 1
    status=${out##*$'\n'} who="an owner of $scope"
    [ "$scope" != instance ] || who="an administrator"
    [ "$status" = 201 ] || { echo "GitLab answered $status when asked to make a runner, so the token's owner must be $who." >&2; exit 1; }
    unmake "${out%$'\n'*}" || exit 1
    setup_done "GitLab lets us manage runners for $scope." "SERVICE_URL=$url" "SERVICE_TOKEN=$SERVICE_TOKEN" "SERVICE_SCOPE=$scope" ;;
  left)
    # Runners that a crash left still have this host's name. 1,000 at most
    # are read.
    case $scope in
      groups/*) list=$api/$scope/runners?type=group_type ;;
      projects/*) list=$api/$scope/runners?type=project_type ;;
      *) list=$api/runners/all?type=instance_type ;;
    esac
    names=
    for page in {1..10}; do
      found=$(call -f "$list&per_page=100&page=$page" | jq -r --arg start "$TESTPILOT_HOST." 'length, (.[] | .description // "" | select(startswith($start) and (.[($start | length):] | test("^[^.]+-[0-9]+-[a-z0-9]+$"))))') || exit 0
      names+=$(tail -n +2 <<<"$found")$'\n'
      [ "$(head -n 1 <<<"$found")" = 100 ] || break
    done
    names=$(sed '/^$/d' <<<"$names")
    [ -n "$names" ] || exit 0
    printf '%s\n' "GitLab still lists these runners with this host's name, and their keys still work." \
      "Delete them under Runners, in the CI/CD settings of $scope." "$(head -n 20 <<<"$names")"
    n=$(wc -l <<<"$names")
    [ "$n" -le 20 ] || echo "and $((n - 20)) more" ;;
  told)
    # What GitLab says of the job TESTPILOT_RUN_ID of the project
    # TESTPILOT_REPOSITORY, and whether GitLab gives it the cache of
    # protected branches and tags, which it keeps apart. That needs read_api.
    # A job that is being canceled is as good as canceled.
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
    # GitLab gives it also to the job that a Maintainer or Owner started, on
    # any branch or tag, since 18.4.5. Its own code asks who started the job
    # before it looks at the branch or tag, and never of which kind that is.
    # A role that is no whole number counts for nothing.
    user=$(jq -r '.user.id // ""' <<<"$job")
    if [ "$protected" = no ] && [[ $user =~ ^[0-9]{1,18}$ ]] && out=$(call -f "$project/members/all/$user"); then
      level=$(jq -r '.access_level // ""' <<<"$out" 2>/dev/null) || level=
      [[ $level =~ ^[0-9]{1,9}$ ]] && [ "$level" -ge 40 ] && protected=yes
    fi
    jq -r --arg trusted "$protected" '"JOB=\(.name // "")", "SHA=\(.commit.id // "")", "REF=\(.ref // "")",
      "EVENT_NAME=\(.pipeline.source // "")", "TRUSTED=\($trusted)",
      ({success: "Succeeded", failed: "Failed", canceled: "Canceled", canceling: "Canceled", skipped: "Skipped"}[.status // ""] // empty | "RESULT=\(.)")
      | gsub("[\\r\\n]"; " ")' <<<"$job" ;;
  *) echo "usage: gitlab.sh start|stop|check|setup|left|told" >&2; exit 2 ;;
esac
