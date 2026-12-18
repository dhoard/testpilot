# Gets jobs from Forgejo 15 or later, such as Codeberg, on a Windows host, as
# forgejo.sh does on the others.
# Settings are SERVICE_URL, SERVICE_TOKEN and SERVICE_SCOPE, which is one of
# orgs/NAME, repos/OWNER/REPO, user or admin.
trap { fail $_ }
. "$PSScriptRoot\lib.ps1"
if ($args[0] -eq 'setup') {
  setupArgs $args[1] 'a Forgejo access token'
  if (-not $env:SERVICE_URL) { $env:SERVICE_URL = 'https://codeberg.org' }
}
$header = 'Authorization', "token $(setting SERVICE_TOKEN 'a Forgejo access token')"
$url = (setting SERVICE_URL 'the address of Forgejo').TrimEnd('/')
$scope = setting SERVICE_SCOPE 'orgs/NAME, or another scope'
$runners = "$url/api/v1/$scope/actions/runners"
function ok($Answer) { $Answer.Status -ge 200 -and $Answer.Status -lt 300 }

switch ($args[0]) {
  'start' {
    # The guest's start-forgejo takes this line apart.
    $body = @{ name = $env:TESTPILOT_NAME; ephemeral = $true } | ConvertTo-Json -Compress
    $r = (need (call POST $runners $body) Forgejo).Body | ConvertFrom-Json
    if ($null -eq $r.id -or -not $r.uuid -or -not $r.token) { fail 'Forgejo made no runner' }
    "$($r.id) $($r.uuid) $($r.token) $url $($env:TESTPILOT_LABELS -replace ',', ' ')"
  }
  'stop' {
    # Forgejo would delete a runner in the middle of a job, so ask first.
    $runner = "$runners/$(($env:TESTPILOT_KEY -split ' ')[0])"
    $answer = call GET $runner
    if ($answer.Status -eq 404) { exit 0 }
    if ($answer.Status -ne 200) { fail "Forgejo answered $($answer.Status)" }
    if (-not $env:TESTPILOT_GONE -and ($answer.Body | ConvertFrom-Json).status -eq 'active') { fail 'the runner is busy' }
    $null = need (call DELETE $runner) Forgejo
  }
  'check' {
    $status = (call GET $runners).Status
    # Forgejo says not found for a wrong name, and for Actions turned off.
    if ($status -eq 404) { fail "Forgejo has no runners for $scope. Check the name, and that Actions is turned on there" }
    if ($status -ne 200) { fail "Forgejo answered $status" }
    "Forgejo lets us manage runners for $scope."
  }
  'setup' {
    if ($scope -cnotmatch '^(orgs/[A-Za-z0-9_.-]+|repos/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+|user|admin)$') { fail 'testpilot setup forgejo.ps1 takes orgs/NAME, repos/OWNER/REPO, user or admin.' }
    $status = (call GET "$url/api/v1/user").Status
    if ($status -eq 401) { fail "Forgejo at $url refused the token, which may be wrong or deleted." }
    if ($status -ne 200) { fail "Forgejo at $url answered $status, so check SERVICE_URL." }
    $need = switch -Wildcard ($scope) { 'orgs/*' { 'organization' } 'repos/*' { 'repository' } default { $scope } }
    $status = (call GET $runners).Status
    if ($status -eq 404) { fail "Forgejo has no runners for $scope, so check the name, and that Actions is turned on there." }
    if ($status -ne 200) { fail "Forgejo answered $status, so give the token the scope write:$need." }
    $made = call POST $runners '{"name": "testpilot-check", "ephemeral": true}'
    if ($made.Status -lt 200 -or $made.Status -gt 209) { fail "Forgejo answered $($made.Status) when asked to make a runner, so give the token the scope write:$need." }
    if (-not (ok (call DELETE "$runners/$(($made.Body | ConvertFrom-Json).id)"))) {
      fail "Forgejo did not let the token delete the runner testpilot-check that it made to try it, so delete it under Actions, Runners, in the settings of $scope."
    }
    [Console]::Error.WriteLine("To say how a job ended, Testpilot reads its repository's tasks, which needs the scope read:repository.")
    setupDone "Forgejo lets us manage runners for $scope." "SERVICE_URL=$url" "SERVICE_TOKEN=$env:SERVICE_TOKEN" "SERVICE_SCOPE=$scope"
  }
  'left' {
    # Runners that a crash left still have this host's name. 1,000 at most
    # are read.
    $start = "$env:TESTPILOT_HOST."
    $names = @(foreach ($page in 1..20) {
        $answer = call GET "$runners`?limit=50&page=$page"
        if (-not (ok $answer)) { exit 0 }
        $found = @(list $answer.Body)
        foreach ($r in $found) {
          $n = "$($r.name)"
          if ($n.StartsWith($start, [StringComparison]::Ordinal) -and $n.Substring($start.Length) -cmatch '^[^.]+-[0-9]+-[a-z0-9]+$') { $n }
        }
        if ($found.Count -ne 50) { break }
      })
    leftOver $names "Forgejo still lists these runners with this host's name." "Delete them under Actions, Runners, in the settings of $scope."
  }
  'told' {
    # What Forgejo says of the task TESTPILOT_RUN_ID of TESTPILOT_REPOSITORY,
    # from the repository's list of tasks, newest first, as forgejo.sh says
    # it. Only a push, a schedule or a run by hand is of the repository's own
    # branches.
    $id = $env:TESTPILOT_RUN_ID
    if (-not $id) { exit 0 }
    $repo = "$env:TESTPILOT_REPOSITORY"
    if ($id -cnotmatch '^[0-9]{1,18}$' -or $repo -cnotmatch '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$') { fail "there is no task $id of $repo to ask about" }
    $mine = switch -Wildcard ($scope) {
      'orgs/*' { $repo.Split('/')[0] -eq $scope.Substring(5) }
      'repos/*' { $repo -eq $scope.Substring(6) }
      default { $true }
    }
    if (-not $mine) { fail "$repo is not in $scope" }
    $n = [long]$id
    $results = @{ success = 'Succeeded'; failure = 'Failed'; cancelled = 'Canceled'; skipped = 'Skipped' }
    foreach ($page in 1..4) {
      $all = @(items ((need (call GET "$url/api/v1/repos/$repo/actions/tasks?limit=50&page=$page") Forgejo).Body | ConvertFrom-Json).workflow_runs)
      $t = $all | Where-Object { [long]$_.id -eq $n } | Select-Object -First 1
      if ($t) {
        $trusted = if (@('push', 'schedule', 'workflow_dispatch') -ccontains "$($t.event)") { 'yes' } else { 'no' }
        $lines = @("JOB=$($t.name)", "SHA=$($t.head_sha)", "REF=$($t.head_branch)", "EVENT_NAME=$($t.event)", "TRUSTED=$trusted")
        if ($t.status -and $results.ContainsKey([string]$t.status)) { $lines += "RESULT=$($results[[string]$t.status])" }
        ($lines | ForEach-Object { $_ -replace '[\r\n]', ' ' }) -join "`n"
        exit 0
      }
      if ($all.Count -lt 50 -or [long]$all[-1].id -lt $n) { break }
    }
    fail "Forgejo's list of the tasks of $repo has no task $id"
  }
  default { fail 'usage: forgejo.ps1 start|stop|check|setup|left|told' 2 }
}
