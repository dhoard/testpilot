# Runs exactly one GitLab job on Windows, with the line services/gitlab.sh
# made, from standard input, as start-gitlab does on Linux and macOS. The job's
# script runs on the machine in PowerShell 7, pwsh, which is GitLab's own
# choice for its shell executor on Windows.
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object Text.UTF8Encoding $false
# The service that watches the machine may end while a job runs, as a restart
# ends it. Then say prints nothing more, and the job goes on.
function say([string]$Line) { try { [Console]::Out.WriteLine($Line) } catch {} }

# GitLab's Docker executor runs Windows containers on Windows, which a job's
# image is not, so a job runs on the machine, and no word is taken.
if ($args.Count) { say "start-gitlab.ps1 takes no word, as a Windows machine runs its jobs itself"; exit 1 }

# A later word of the line, which a later service may add, is passed over.
$words = [Console]::In.ReadLine() -split ' '
$null, $token, $url = $words[0..2]
# A pool with CACHE ends the line with cache=ADDRESS, where Testpilot keeps
# the job's cache for its project alone, as S3 does.
$cache = ''
foreach ($word in $words) { if ($word -match '^cache=http://(127\.0\.0\.1:[0-9]+)$') { $cache = $Matches[1] } }
$runner = (Get-Command gitlab-runner).Source

$dir = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
New-Item -ItemType Directory $dir | Out-Null
[IO.File]::WriteAllText("$dir\config.toml", @"
[[runners]]
  name = "testpilot"
  url = "$url"
  token = "$token"
  executor = "shell"
  shell = "pwsh"
"@)
if ($cache) {
  [IO.File]::AppendAllText("$dir\config.toml", @"

  [runners.cache]
    Type = "s3"
    Shared = true
    [runners.cache.s3]
      ServerAddress = "$cache"
      AccessKey = "testpilot"
      SecretKey = "testpilot"
      BucketName = "testpilot"
      BucketLocation = "us-east-1"
      Insecure = true
"@)
}

# The runner logs to standard error, which cmd joins to its output in order.
# The run log looks for the lines that GitHub's runner prints.
$start = New-Object Diagnostics.ProcessStartInfo $env:ComSpec
$start.Arguments = "/d /s /c `"`"$runner`" --log-format text run-single --config config.toml --runner testpilot --max-builds 1 2>&1`""
$start.WorkingDirectory = $dir
$start.UseShellExecute = $false
$start.RedirectStandardInput = $true
$start.RedirectStandardOutput = $true
$start.StandardOutputEncoding = [Text.Encoding]::UTF8
$p = [Diagnostics.Process]::Start($start)
# The runner gets no standard input, which is kept for the answer below.
$p.StandardInput.Close()
$result = ''
$repoAt = 'repo_url="' + [regex]::Escape("$url/") + '(.*?)(\.git)?"'
while ($null -ne ($line = $p.StandardOutput.ReadLine())) {
  say $line
  if ($line -like '*msg="Starting runner for *') { say 'Listening for Jobs' }
  elseif ($line -like '*msg="Checking for jobs... received"*') {
    $repo = if ($line -match $repoAt) { $Matches[1] } else { '' }
    $job = if ($line -match ' job_name=("([^"]*)"|([^ ]*))') { "$($Matches[2])$($Matches[3])" } else { '' }
    $id = if ($line -match ' job=([0-9]+)( |$)') { $Matches[1] } else { '' }
    say "::testpilot:: REPOSITORY=$repo"
    say "::testpilot:: JOB=$job"
    if ($id) { say "::testpilot:: RUN_ID=$id" }
    say "Running job: $job"
  }
  elseif ($line -like '*msg="Job succeeded"*') { $result = 'Succeeded' }
  elseif ($line -like '*msg="Job failed*') { $result = 'Failed' }
}
$p.WaitForExit()

# GitLab's runner says that a job failed when it was canceled too. So the
# machine asks Testpilot, which asks GitLab, and reads the answer within two
# minutes. Without one, what the runner said stands.
if ($result) {
  say '::testpilot:: ENDED'
  $answer = ''
  try {
    $read = [Console]::In.ReadLineAsync()
    if ($read.Wait(120000)) { $answer = $read.Result }
  } catch {}
  if (@('Succeeded', 'Failed', 'Canceled', 'Skipped') -cnotcontains $answer) { $answer = $result }
  say "Job completed with result: $answer"
}
exit $p.ExitCode
