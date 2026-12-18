# Gets jobs from Bitbucket Cloud on a Windows host, as bitbucket.sh does on
# the others, which says more of why each step is as it is.
# Settings are SERVICE_TOKEN, an API token of an Atlassian account, and
# SERVICE_SCOPE, which is workspaces/NAME or repositories/WORKSPACE/REPO.
trap { fail $_ }
. "$PSScriptRoot\lib.ps1"
if ($args[0] -eq 'setup') { setupArgs $args[1] 'an API token of your Atlassian account, with scopes, for the app Bitbucket' }
$header = 'Authorization', "Bearer $(setting SERVICE_TOKEN 'an API token of an Atlassian account')"
$url = if ($env:SERVICE_URL) { $env:SERVICE_URL.TrimEnd('/') } else { 'https://api.bitbucket.org' }
$scope = setting SERVICE_SCOPE 'workspaces/NAME, or another scope'
if ($scope -cnotmatch '^(workspaces|repositories/[A-Za-z0-9_.-]+)/[A-Za-z0-9_.-]+$') { fail 'SERVICE_SCOPE must be workspaces/NAME or repositories/WORKSPACE/REPO' 2 }
$api = "$url/2.0/$scope"
$runners = "$api/pipelines-config/runners"
function runner([string]$Id) { "$runners/%7B$Id%7D" }
function bare([string]$Id) { $Id.Trim('{', '}') }

# ask makes a request and gives the answer read as JSON, or true if it has
# none. An answer that is an error says why, and fails, unless it is not
# found and Missing is set, and then it gives nothing.
function ask([string]$Method, [string]$Url, $Body, [switch]$Missing) {
  $answer = call $Method $Url $Body
  if ($answer.Status -ge 200 -and $answer.Status -lt 300) {
    if ($answer.Body) { return $answer.Body | ConvertFrom-Json }
    return $true
  }
  if ($Missing -and $answer.Status -eq 404) { return }
  $why = try {
    $e = $answer.Body | ConvertFrom-Json
    $words = @(@($e.error.message, $e.message) | Where-Object { $_ } | Select-Object -First 1)
    if ($e.error.detail.required) { $words += "The token needs $($e.error.detail.required -join ' and ')." }
    ' ' + ($words -join ' ')
  } catch { '' }
  fail ("Bitbucket answered $($answer.Status).$why".TrimEnd())
}
function json($Value) { ConvertTo-Json -InputObject $Value -Compress -Depth 5 }

# named gives the ID and the name of each runner whose name is Start and
# then what matches Rest. It reads 1,000 runners at most, ten times what
# Atlassian says a workspace supports.
function named([string]$Start, [string]$Rest) {
  foreach ($page in 1..10) {
    $values = @((ask GET "$runners`?pagelen=100&page=$page").values)
    foreach ($r in $values) {
      if ($r.name.StartsWith($Start, [StringComparison]::Ordinal) -and $r.name.Substring($Start.Length) -cmatch $Rest) { "$(bare $r.uuid) $($r.name)" }
    }
    if ($values.Count -ne 100) { break }
  }
}

# unmake deletes the runner that check or setup made, or names it.
function unmake([string]$Id) {
  $status = (call DELETE (runner $Id)).Status
  if (($status -lt 200 -or $status -ge 300) -and $status -ne 404) {
    fail "Bitbucket did not let the token delete the runner testpilot-check that it made to try it, so delete it under Runners, in the Pipelines settings of $scope."
  }
}

# away keeps new steps from the runner in TESTPILOT_KEY, and the step it has
# goes on. It is left with the label of another kind of runner, which no step
# for a machine of ours asks for. With Missing it reports whether the runner
# was there, and else one that is not fails.
function away([switch]$Missing) {
  $null -ne (ask PUT (runner ($env:TESTPILOT_KEY -split ' ')[0]) (json @{ name = $env:TESTPILOT_NAME; labels = @('linux.arm64') }) -Missing:$Missing)
}

switch ($args[0]) {
  'start' {
    $labels = New-Object 'Collections.Generic.SortedSet[string]' ([StringComparer]::Ordinal)
    foreach ($l in $env:TESTPILOT_LABELS.ToLowerInvariant().Split(',')) {
      $l = ($l -creplace '[^a-z0-9]+', '.').Trim('.')
      if ($l -cnotmatch '^($|self\.hosted$|linux|macos|windows|bitbucket|atlassian)') { $null = $labels.Add($l) }
    }
    if ($labels.Count -gt 10) { fail "Bitbucket takes ten labels of your own, and these are more. $(json @($labels))" 2 }
    # The IDs of the workspace and the repository, and the runners a slot
    # left behind, are seen to once each time the pool starts.
    $prefix = $env:TESTPILOT_NAME -replace '-[^-]*$', ''
    $temp = if ($env:TMPDIR) { $env:TMPDIR } else { [IO.Path]::GetTempPath() }
    $memo = Join-Path $temp "testpilot-bitbucket-$prefix"
    $parent = if ($PSVersionTable.PSVersion.Major -ge 6) { (Get-Process -Id $PID).Parent } else { Get-Process -Id (Get-CimInstance Win32_Process -Filter "ProcessId = $PID").ParentProcessId }
    # Linux, where tests run this, gives the time a little differently each
    # time it is asked, so it is taken to the second.
    $pool = "$($parent.Id) $($parent.StartTime.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ss'))"
    $was, $ids = if (Test-Path $memo) { Get-Content $memo -TotalCount 2 }
    if ($was -ne $pool) {
      $at = ask GET $api
      $ids = (@($at.workspace.uuid, $at.uuid) | Where-Object { $_ } | ForEach-Object { bare $_ }) -join ' '
      if (-not $ids) { fail 'Bitbucket did not say the IDs of the scope' }
      foreach ($left in @(named "$prefix-" '^[a-z0-9]+$')) {
        $null = ask DELETE (runner $left.Split(' ')[0]) -Missing
      }
      Set-Content -Path $memo -Value $pool, $ids -Encoding ascii
    }
    # A pool whose LABELS has windows or macos has Bitbucket's runner of that
    # system, whose label is Bitbucket's own, and so has one of start-bitbucket.ps1.
    $kind = 'linux.shell'
    if ("$env:GUEST_CMD" -like '*start-bitbucket docker*') { $kind = 'linux' }
    $own = ("$env:LABELS".ToLowerInvariant() -split '[, ]+')
    if ($own -contains 'windows' -or "$env:GUEST_CMD" -like '*start-bitbucket.ps1*') { $kind = 'windows' }
    elseif ($own -contains 'macos') { $kind = 'macos' }
    # The guest's start-bitbucket takes this line apart.
    $r = ask POST $runners (json @{ name = $env:TESTPILOT_NAME; labels = @(@($kind) + @($labels)) })
    $key = @((bare "$($r.uuid)"), $r.oauth_client.id, $r.oauth_client.secret, $ids)
    if ($key -contains $null -or $key -contains '') { fail 'Bitbucket made no runner' }
    $key -join ' '
  }
  'stop' {
    $at = runner ($env:TESTPILOT_KEY -split ' ')[0]
    if (-not $env:TESTPILOT_GONE) {
      # Bitbucket would delete a runner in the middle of a step, and the step
      # would never end. So steps are kept from it first, and then it is
      # asked what it is doing.
      if (-not (away -Missing)) { exit 0 }
      $state = (ask GET $at).state
      if (-not $state -or $state.PSObject.Properties.Name -notcontains 'status' -or $state.PSObject.Properties.Name -contains 'step') { fail 'the runner is busy, or Bitbucket did not say that it is idle' }
    }
    $null = ask DELETE $at -Missing
  }
  'check' {
    # Making a runner and deleting it needs no more permission than the rest.
    $null = ask GET $api
    unmake (bare (ask POST $runners '{"name": "testpilot-check", "labels": ["linux.shell"]}').uuid)
    "Bitbucket lets us manage runners for $scope."
  }
  'setup' {
    $status = (call GET $api).Status
    switch ($status) {
      200 {}
      401 { fail 'Bitbucket refused the token, which must be an API token with scopes, for the app Bitbucket.' }
      403 {
        $read = if ($scope -like 'workspaces/*') { 'read:workspace:bitbucket' } else { 'read:repository:bitbucket' }
        fail "The token needs the scope $read, and read:runner:bitbucket and write:runner:bitbucket."
      }
      404 { fail "Bitbucket has no $scope that this token can see, so check the name." }
      default { fail "Bitbucket answered $status." }
    }
    $made = call POST $runners '{"name": "testpilot-check", "labels": ["linux.shell"]}'
    $id = if ($made.Status -ge 200 -and $made.Status -lt 300) { bare "$(($made.Body | ConvertFrom-Json).uuid)" }
    if (-not $id) { fail "Bitbucket did not let the token make a runner, so it needs read:runner:bitbucket and write:runner:bitbucket, and its owner must be an admin of $scope." }
    unmake $id
    setupDone "Bitbucket lets us manage runners for $scope." "SERVICE_TOKEN=$env:SERVICE_TOKEN" "SERVICE_SCOPE=$scope"
  }
  'left' {
    $names = @(named "$env:TESTPILOT_HOST." '^[^.]+-[0-9]+-[a-z0-9]+$' | ForEach-Object { $_.Split(' ', 2)[1] })
    if (-not $names) { exit 0 }
    # One string, so that its lines end as on the other systems.
    $lines = @("Bitbucket still lists these runners with this host's name, and their keys still work.",
      "Delete them under Runners, in the Pipelines settings of $scope.") + @($names | Select-Object -First 20)
    if ($names.Count -gt 20) { $lines += "and $($names.Count - 20) more" }
    $lines -join "`n"
  }
  # Bitbucket fails a step when no runner with its labels is online.
  'online' {}
  'pause' { $null = away }
  'name' {
    # The name of a step, as bitbucket.sh says, which needs
    # read:pipeline:bitbucket.
    $step, $run, $repo = $env:TESTPILOT_JOB, $env:TESTPILOT_RUN_ID, $env:TESTPILOT_REPOSITORY
    if (-not $step) { exit 0 }
    if ($step -cnotmatch '^[A-Za-z0-9-]{1,64}$' -or $run -cnotmatch '^[A-Za-z0-9-]{1,64}$' -or $repo -cnotmatch '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$') { fail "there is no step $step of $repo to ask about" }
    $own = if ($scope.StartsWith('workspaces/')) { $repo.Split('/')[0] -eq $scope.Substring(11) } else { $repo -eq $scope.Substring(13) }
    if (-not $own) { fail "$repo is not of $scope" }
    $at = if ($scope.StartsWith('workspaces/')) { "$url/2.0/repositories/$repo" } else { $api }
    $answer = call GET "$at/pipelines/%7B$run%7D/steps/%7B$step%7D"
    if ($answer.Status -eq 401 -or $answer.Status -eq 403) { fail 'Bitbucket did not let the token read the step, which needs the scope read:pipeline:bitbucket.' }
    if ($answer.Status -lt 200 -or $answer.Status -ge 300) { fail "Bitbucket answered $($answer.Status)." }
    $name = ($answer.Body | ConvertFrom-Json).name
    if ($name) { "$name".Split("`n")[0] }
  }
  default { fail 'usage: bitbucket.ps1 start|stop|check|setup|left|online|pause|name' 2 }
}
