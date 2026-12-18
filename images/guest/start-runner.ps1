# Runs exactly one job with the runner configuration from standard input,
# and prints the details testpilot-job-hook.ps1 saves about it.
$ErrorActionPreference = 'Stop'
function say([string]$Line) { try { [Console]::Out.WriteLine($Line) } catch {} }
$words = [Console]::In.ReadLine() -split ' '
$key = $words[0]
# A pool with SERVICE_CA ends the line with ca=CERTIFICATES, the authority
# that a server of your own has its certificate from. Each goes among this
# machine's trusted roots, which GitHub's runner, git's own checking by Windows and every other program read. The machine is this one job's, and
# no checking is turned off.
function trustAuthority([string[]]$Words) {
  $own = @($Words | Where-Object { $_ -like 'ca=?*' } | Select-Object -Last 1)
  if (-not $own) { return @() }
  $ders = @($own[0].Substring(3) -split ',' | ForEach-Object { , [Convert]::FromBase64String($_) })
  try {
    $roots = New-Object Security.Cryptography.X509Certificates.X509Store 'Root', 'LocalMachine'
    $roots.Open('ReadWrite')
    foreach ($der in $ders) { $roots.Add((New-Object Security.Cryptography.X509Certificates.X509Certificate2 (, $der))) }
    $roots.Close()
  } catch {
    say "The authority of SERVICE_CA could not be put among this machine's trusted roots, as the user that runs jobs here is no administrator. Put it there in the image, or let that user be one. Windows said $($_.Exception.GetBaseException().Message)"
    exit 1
  }
  $ders
}
$authority = @(trustAuthority $words)
# What a job's actions run in reads a file and not Windows' roots.
if ($authority) {
  $pem = ($authority | ForEach-Object { "-----BEGIN CERTIFICATE-----`n" + [Convert]::ToBase64String($_, 'InsertLineBreaks') + "`n-----END CERTIFICATE-----`n" }) -join ''
  [IO.File]::WriteAllText('C:\testpilot\authority.pem', $pem)
  $env:NODE_EXTRA_CA_CERTS = 'C:\testpilot\authority.pem'
}
$job = 'C:\testpilot\job.txt'
Remove-Item $job -ErrorAction SilentlyContinue
$env:ACTIONS_RUNNER_HOOK_JOB_STARTED = 'C:\testpilot\testpilot-job-hook.ps1'

$p = Start-Process C:\actions-runner\run.cmd -ArgumentList '--jitconfig', $key -NoNewWindow -PassThru
$null = $p.Handle  # needed to read ExitCode later
$shown = $false
while (-not $p.HasExited) {
  if (-not $shown -and (Test-Path $job)) { Get-Content $job; $shown = $true }
  Start-Sleep -Milliseconds 500
}
if (-not $shown -and (Test-Path $job)) { Get-Content $job }
exit $p.ExitCode
