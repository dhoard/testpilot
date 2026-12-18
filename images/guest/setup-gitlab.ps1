# Adds GitLab's runner to a Windows guest, with Git and PowerShell 7, which
# its shell executor runs a job's script in. Run it after setup-windows.ps1,
# from an elevated PowerShell.
#
#   powershell -ExecutionPolicy Bypass -File setup-gitlab.ps1
param([string]$Version = '19.6.2')
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
. "$PSScriptRoot\fetch.ps1"
& "$PSScriptRoot\setup-git.ps1"
$arm = $env:PROCESSOR_ARCHITECTURE -eq 'ARM64'

# PowerShell 7.7 comes for Windows as a zip, with no installer, so it goes
# where the installer put it, on the path of every program.
if (-not (Get-Command pwsh -ErrorAction SilentlyContinue)) {
  $file = gitHubAsset PowerShell/PowerShell "^PowerShell-[0-9.]+-win-$(if ($arm) { 'arm64' } else { 'x64' })\.zip$"
  $zip = "$env:TEMP\pwsh.zip"
  checked $zip $file.Sum $file.Url
  $to = "$env:ProgramFiles\PowerShell\7"
  Expand-Archive $zip $to -Force
  Remove-Item $zip
  if (-not (Test-Path "$to\pwsh.exe")) { throw "PowerShell 7 did not unpack to $to" }
  $path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
  if (($path -split ';') -notcontains $to) { [Environment]::SetEnvironmentVariable('Path', "$path;$to", 'Machine') }
}

# GitLab serves it from one bucket, which S3 answers for at two addresses,
# with the sum of each file.
$name = "gitlab-runner-windows-$(if ($arm) { 'arm64' } else { 'amd64' }).exe"
$sums = "$env:TEMP\gitlab-runner.sha256"
download $sums "https://s3.dualstack.us-east-1.amazonaws.com/gitlab-runner-downloads/v$Version/release.sha256", "https://gitlab-runner-downloads.s3.amazonaws.com/v$Version/release.sha256"
$sum = (Get-Content $sums | Where-Object { $_ -match "^([0-9a-f]{64})\s+\*?binaries/$([regex]::Escape($name))$" } | Select-Object -First 1)
Remove-Item $sums
if (-not $sum) { throw "GitLab gave no sum for $name" }
New-Item -ItemType Directory -Force C:\testpilot\bin | Out-Null
checked C:\testpilot\bin\gitlab-runner.exe ($sum -split '\s+')[0] "https://s3.dualstack.us-east-1.amazonaws.com/gitlab-runner-downloads/v$Version/binaries/$name", "https://gitlab-runner-downloads.s3.amazonaws.com/v$Version/binaries/$name"

# A job finds the runner by its name, as it calls it for its artifacts and
# cache.
$path = [Environment]::GetEnvironmentVariable('Path', 'Machine')
if (($path -split ';') -notcontains 'C:\testpilot\bin') { [Environment]::SetEnvironmentVariable('Path', "$path;C:\testpilot\bin", 'Machine') }
New-Item -ItemType Directory -Force C:\testpilot | Out-Null
Copy-Item "$PSScriptRoot\start-gitlab.ps1" C:\testpilot\
Write-Host "Done. Shut the guest down and use its disk as the image."
