# Gets jobs from GitLab, at gitlab.com or a server of your own, on a Windows
# host, as gitlab.sh does on the others.
# Settings are SERVICE_URL, SERVICE_TOKEN and SERVICE_SCOPE, which is one of
# groups/ID, projects/ID or instance.
trap { fail $_ }
. "$PSScriptRoot\lib.ps1"
if ($args[0] -eq 'setup') { setupArgs $args[1] 'a GitLab access token with the scopes create_runner, manage_runner and read_api' }
$header = 'PRIVATE-TOKEN', (setting SERVICE_TOKEN 'a GitLab access token')
$url = if ($env:SERVICE_URL) { $env:SERVICE_URL.TrimEnd('/') } else { 'https://gitlab.com' }
$api = "$url/api/v4"
$scope = setting SERVICE_SCOPE 'groups/ID, or another scope'
$owner = switch -Wildcard ($scope) {
  'groups/*' { @{ runner_type = 'group_type'; group_id = $scope.Split('/', 2)[1] } }
  'projects/*' { @{ runner_type = 'project_type'; project_id = $scope.Split('/', 2)[1] } }
  'instance' { @{ runner_type = 'instance_type' } }
  default { fail 'SERVICE_SCOPE must be groups/ID, projects/ID or instance' 2 }
}
function create([hashtable]$More) {
  $form = $owner.Clone()
  foreach ($k in $More.Keys) { $form[$k] = $More[$k] }
  (need (call POST "$api/user/runners" $form) GitLab).Body | ConvertFrom-Json
}
function ok($Answer) { $Answer.Status -ge 200 -and $Answer.Status -lt 300 }

# unmake deletes a runner that check or setup made, by its ID, or else by
# its own token, as gitlab.sh's does, so that none is left paused at GitLab.
function unmake($Made) {
  if (ok (call DELETE "$api/runners/$($Made.id)")) { return }
  if ($Made.token -and (call DELETE "$api/runners" @{ token = [string]$Made.token }).Status -eq 204) {
    fail "GitLab did not let the token delete a runner, so it needs the scope manage_runner, and its owner must be an owner of $scope."
  }
  fail "GitLab did not let the token delete the runner $($Made.id) that it made to try it, so delete it under Runners, in the CI/CD settings of $scope."
}

switch ($args[0]) {
  'start' {
    # The guest's start-gitlab takes this line apart.
    $r = create @{ run_untagged = 'false'; description = $env:TESTPILOT_NAME; tag_list = $env:TESTPILOT_LABELS }
    if (-not $r.id -or -not $r.token) { fail 'GitLab made no runner' }
    "$($r.id) $($r.token) $url"
  }
  'stop' {
    $runner = "$api/runners/$(($env:TESTPILOT_KEY -split ' ')[0])"
    # GitLab would delete a runner in the middle of a job. So pause it, which
    # keeps new jobs away, and give a request already on its way time to land.
    # Whatever the runner says about itself after that stays true.
    $status = (call PUT $runner @{ paused = 'true' }).Status
    if ($status -eq 404) { exit 0 }
    if ($status -ne 200) { fail "GitLab answered $status" }
    if (-not $env:TESTPILOT_GONE) {
      Start-Sleep 3
      $state = ((need (call GET $runner) GitLab).Body | ConvertFrom-Json).job_execution_status
      if ($state -ne 'idle') { fail 'the runner is busy' }
    }
    $null = need (call DELETE $runner) GitLab
  }
  'check' {
    # Making a runner and deleting it needs no more permission than the rest.
    unmake (create @{ paused = 'true' })
    "GitLab lets us manage runners for $scope."
  }
  'setup' {
    # Each answer that GitLab can give is told apart, so that a person
    # learns which of the token, the scope and the role is wrong.
    $self = call GET "$api/personal_access_tokens/self"
    if ($self.Status -eq 401) { fail "GitLab at $url refused the token, which may be wrong, revoked or expired." }
    if ($self.Status -eq 200) {
      $scopes = @(items ($self.Body | ConvertFrom-Json).scopes)
      foreach ($need in 'create_runner', 'manage_runner') {
        if ($scopes -cnotcontains $need -and $scopes -cnotcontains 'api') { fail "The token needs the scope $need, and has $($scopes -join ' ')." }
      }
      # A GitLab under a path of its host, such as https://example.com/gitlab,
      # takes manage_runner for nothing, and answers 403 to a runner paused
      # or deleted by it. It allows that scope where a request's path begins
      # with /api/v4/runners/, which no path does there. So the token needs
      # api there.
      # https://gitlab.com/gitlab-org/gitlab/-/blob/master/lib/api/ci/runners.rb
      if (($url -replace '^[a-z]+://', '') -like '*/*' -and $scopes -cnotcontains 'api') {
        fail "A GitLab under a path of its host, as $url is, takes the scope manage_runner for nothing, so the token needs the scope api there, and has $($scopes -join ' ')."
      }
      if ($scopes -cnotcontains 'read_api' -and $scopes -cnotcontains 'api') {
        [Console]::Error.WriteLine('Without the scope read_api, a job shows no result, KEEP_FAILED keeps no machine, and every job counts as one of an unprotected branch for its cache.')
      }
    }
    if ($scope -ne 'instance' -and (call GET "$api/$scope").Status -ne 200) { fail "GitLab shows this token no $scope, so check the ID on its page." }
    $form = $owner.Clone()
    $form.paused = 'true'
    $made = call POST "$api/user/runners" $form
    $who = if ($scope -eq 'instance') { 'an administrator' } else { "an owner of $scope" }
    if ($made.Status -ne 201) { fail "GitLab answered $($made.Status) when asked to make a runner, so the token's owner must be $who." }
    unmake ($made.Body | ConvertFrom-Json)
    setupDone "GitLab lets us manage runners for $scope." "SERVICE_URL=$url" "SERVICE_TOKEN=$env:SERVICE_TOKEN" "SERVICE_SCOPE=$scope"
  }
  'left' {
    # Runners that a crash left still have this host's name. 1,000 at most
    # are read.
    $list = switch -Wildcard ($scope) {
      'groups/*' { "$api/$scope/runners?type=group_type" }
      'projects/*' { "$api/$scope/runners?type=project_type" }
      default { "$api/runners/all?type=instance_type" }
    }
    $start = "$env:TESTPILOT_HOST."
    $names = @(foreach ($page in 1..10) {
        $answer = call GET "$list&per_page=100&page=$page"
        if (-not (ok $answer)) { exit 0 }
        $found = @(list $answer.Body)
        foreach ($r in $found) {
          $d = "$($r.description)"
          if ($d.StartsWith($start, [StringComparison]::Ordinal) -and $d.Substring($start.Length) -cmatch '^[^.]+-[0-9]+-[a-z0-9]+$') { $d }
        }
        if ($found.Count -ne 100) { break }
      })
    leftOver $names "GitLab still lists these runners with this host's name, and their keys still work." "Delete them under Runners, in the CI/CD settings of $scope."
  }
  'told' {
    # What GitLab says of the job TESTPILOT_RUN_ID of the project
    # TESTPILOT_REPOSITORY, and whether GitLab gives it the cache of
    # protected branches and tags, as gitlab.sh says it.
    $id = $env:TESTPILOT_RUN_ID
    if (-not $id) { exit 0 }
    $repo = "$env:TESTPILOT_REPOSITORY"
    if ($id -cnotmatch '^[0-9]{1,18}$' -or $repo -cnotmatch '^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+){1,20}$') { fail "there is no job $id of $repo to ask about" }
    $project = "$api/projects/$([uri]::EscapeDataString($repo))"
    $job = (need (call GET "$project/jobs/$id") GitLab).Body | ConvertFrom-Json
    $kind = if ($job.tag -eq $true) { 'protected_tags' } else { 'repository/branches' }
    $protected = 'no'
    if ($job.ref) {
      $answer = call GET "$project/$kind/$([uri]::EscapeDataString([string]$job.ref))"
      if ((ok $answer) -and ($kind -eq 'protected_tags' -or ($answer.Body | ConvertFrom-Json).protected -eq $true)) { $protected = 'yes' }
    }
    # GitLab gives it also to the job that a Maintainer or Owner started, on
    # any branch or tag, as gitlab.sh says it.
    $user = "$($job.user.id)"
    if ($protected -eq 'no' -and $user -cmatch '^[0-9]{1,18}$') {
      $answer = call GET "$project/members/all/$user"
      $level = if (ok $answer) { "$(($answer.Body | ConvertFrom-Json).access_level)" } else { '' }
      if ($level -cmatch '^[0-9]{1,9}$' -and [int]$level -ge 40) { $protected = 'yes' }
    }
    $results = @{ success = 'Succeeded'; failed = 'Failed'; canceled = 'Canceled'; canceling = 'Canceled'; skipped = 'Skipped' }
    $lines = @("JOB=$($job.name)", "SHA=$($job.commit.id)", "REF=$($job.ref)", "EVENT_NAME=$($job.pipeline.source)", "TRUSTED=$protected")
    if ($job.status -and $results.ContainsKey([string]$job.status)) { $lines += "RESULT=$($results[[string]$job.status])" }
    ($lines | ForEach-Object { $_ -replace '[\r\n]', ' ' }) -join "`n"
  }
  default { fail 'usage: gitlab.ps1 start|stop|check|setup|left|told' 2 }
}
