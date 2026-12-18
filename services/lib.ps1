# Shared by the service scripts for a Windows host, as lib.sh is by the
# others. Each sets $header to the name and value of the header that carries
# its token, and makes its requests with call. They need nothing but the
# Windows PowerShell that every Windows has.
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Net.Http
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
$handler = New-Object Net.Http.HttpClientHandler
# With SERVICE_CA, a file of the authority that a server of your own has its
# certificate from, the server is checked by it and by the ones Windows
# trusts. A certificate that Windows does not trust is taken only when it
# is for the name that was asked, is in its time, and its chain ends at a
# certificate of that file with every signature right. No checking is
# turned off. The check is compiled, as one written here would run on a
# thread that has no PowerShell.
if ($env:SERVICE_CA) {
  if (-not (Test-Path -LiteralPath $env:SERVICE_CA -PathType Leaf)) { [Console]::Error.WriteLine("SERVICE_CA names $env:SERVICE_CA, which cannot be read"); exit 1 }
  if (-not ('TestpilotAuthority' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Net.Security;
using System.Security.Cryptography.X509Certificates;
public static class TestpilotAuthority {
  public static X509Certificate2Collection Own = new X509Certificate2Collection();
  public static bool Check(object sender, X509Certificate cert, X509Chain chain, SslPolicyErrors errors) {
    if (errors == SslPolicyErrors.None) return true;
    if (errors != SslPolicyErrors.RemoteCertificateChainErrors || cert == null) return false;
    using (X509Chain own = new X509Chain()) {
      own.ChainPolicy.RevocationMode = X509RevocationMode.NoCheck;
      own.ChainPolicy.VerificationFlags = X509VerificationFlags.AllowUnknownCertificateAuthority;
      own.ChainPolicy.ExtraStore.AddRange(Own);
      if (chain != null) foreach (X509ChainElement e in chain.ChainElements) own.ChainPolicy.ExtraStore.Add(e.Certificate);
      if (!own.Build(new X509Certificate2(cert))) return false;
      foreach (X509ChainStatus s in own.ChainStatus)
        if (s.Status != X509ChainStatusFlags.NoError && s.Status != X509ChainStatusFlags.UntrustedRoot && s.Status != X509ChainStatusFlags.PartialChain) return false;
      foreach (X509ChainElement e in own.ChainElements)
        foreach (X509Certificate2 mine in Own)
          if (Convert.ToBase64String(mine.RawData) == Convert.ToBase64String(e.Certificate.RawData)) return true;
      return false;
    }
  }
}
'@
  }
  $pem = [IO.File]::ReadAllText($env:SERVICE_CA)
  foreach ($m in [regex]::Matches($pem, '-----BEGIN CERTIFICATE-----([A-Za-z0-9+/=\s]+)-----END CERTIFICATE-----')) {
    [void][TestpilotAuthority]::Own.Add((New-Object Security.Cryptography.X509Certificates.X509Certificate2 (, [Convert]::FromBase64String(($m.Groups[1].Value -replace '\s', '')))))
  }
  if ([TestpilotAuthority]::Own.Count -eq 0) { [Console]::Error.WriteLine("SERVICE_CA names $env:SERVICE_CA, which holds no certificate in PEM"); exit 1 }
  $check = [TestpilotAuthority].GetMethod('Check')
  if ($PSVersionTable.PSEdition -eq 'Core') {
    # PowerShell 7 asks its handler.
    $handler.ServerCertificateCustomValidationCallback = [Delegate]::CreateDelegate([Func[Net.Http.HttpRequestMessage, Security.Cryptography.X509Certificates.X509Certificate2, Security.Cryptography.X509Certificates.X509Chain, Net.Security.SslPolicyErrors, bool]], $check)
  } else {
    # Windows PowerShell asks this, for every request of this script alone.
    [Net.ServicePointManager]::ServerCertificateValidationCallback = [Delegate]::CreateDelegate([Net.Security.RemoteCertificateValidationCallback], $check)
  }
}
$client = New-Object Net.Http.HttpClient $handler
$client.Timeout = [TimeSpan]::FromSeconds(30)

# A script says what went wrong on one line of its errors, and fails. Each
# has trap { fail $_ } at its top, so that nothing else fails another way.
function fail([string]$Why, [int]$Code = 1) { [Console]::Error.WriteLine($Why); exit $Code }
function setting([string]$Name, [string]$Why) {
  $v = [Environment]::GetEnvironmentVariable($Name)
  if (-not $v) { fail "set $Name to $Why" }
  $v
}

# call makes a request and gives its status and body. A body that is a
# hashtable is sent as a form, and a string as JSON. A service that has had
# too many requests answers 429, and call then prints the line that tells
# Testpilot so, with the seconds to stay away if Retry-After gives them.
# Testpilot does the waiting.
function call([string]$Method, [string]$Url, $Body) {
  $request = New-Object Net.Http.HttpRequestMessage ([Net.Http.HttpMethod]::new($Method)), $Url
  $null = $request.Headers.TryAddWithoutValidation($header[0], $header[1])
  if ($Body -is [hashtable]) {
    $form = New-Object 'Collections.Generic.List[Collections.Generic.KeyValuePair[string,string]]'
    foreach ($k in $Body.Keys) { $form.Add((New-Object 'Collections.Generic.KeyValuePair[string,string]' $k, $Body[$k])) }
    $request.Content = New-Object Net.Http.FormUrlEncodedContent (, $form)
  } elseif ($null -ne $Body) {
    $request.Content = New-Object Net.Http.StringContent $Body, ([Text.Encoding]::UTF8), 'application/json'
    # Some services take application/json and nothing after it.
    $request.Content.Headers.ContentType.CharSet = $null
  }
  try {
    $answer = $client.SendAsync($request).GetAwaiter().GetResult()
  } catch {
    fail "$Method $Url failed, $($_.Exception.GetBaseException().Message)"
  }
  $status = [int]$answer.StatusCode
  if ($status -eq 429) {
    $after = $answer.Headers.RetryAfter
    $secs = if ($after -and $null -ne $after.Delta) { [int]$after.Delta.TotalSeconds } else { '' }
    [Console]::Error.WriteLine("::testpilot:: WAIT=$secs")
  }
  [pscustomobject]@{ Status = $status; Body = $answer.Content.ReadAsStringAsync().GetAwaiter().GetResult() }
}

# need fails unless the answer was a success, as curl -f does, naming who
# answered.
function need($Answer, [string]$Who) {
  if ($Answer.Status -lt 200 -or $Answer.Status -ge 300) { fail "$Who answered $($Answer.Status)" }
  $Answer
}

# list gives the items of a JSON array one by one, and none for an empty one,
# as Windows PowerShell and PowerShell 7 read an array differently.
function items($Value) { foreach ($v in $Value) { $v } }
function list([string]$Json) { items (ConvertFrom-Json $Json) }

# setupArgs takes, for the word setup, the scope from the name that follows
# it, and asks for the token on the terminal if SERVICE_TOKEN is not set,
# without showing it.
function setupArgs([string]$Scope, [string]$What) {
  $env:SERVICE_SCOPE = $Scope
  if ($env:SERVICE_TOKEN) { return }
  [Console]::Error.Write("Paste $What. It is not shown. ")
  $token = ''
  if ([Console]::IsInputRedirected) { $token = [Console]::In.ReadLine() }
  else {
    while (($k = [Console]::ReadKey($true)).Key -ne 'Enter') {
      if ($k.Key -ne 'Backspace') { $token += $k.KeyChar }
      elseif ($token) { $token = $token.Substring(0, $token.Length - 1) }
    }
  }
  [Console]::Error.WriteLine()
  if (-not $token) { fail 'No token was given.' }
  $env:SERVICE_TOKEN = $token
}

# setupDone says what setup found, and prints the settings that follow it,
# for host.env.
function setupDone([string]$Said) {
  [Console]::Error.WriteLine($Said)
  $lines = @($args)
  if ($env:SERVICE_CA) { $lines += "SERVICE_CA=$((Resolve-Path -LiteralPath $env:SERVICE_CA).Path)" }
  $lines -join "`n"
}

# leftOver prints the names of runners that a crash left, twenty at most,
# after what it says of them.
function leftOver([string[]]$Names, [string]$Said, [string]$Where) {
  if (-not $Names) { return }
  # One string, so that its lines end as on the other systems.
  $lines = @($Said, $Where) + @($Names | Select-Object -First 20)
  if ($Names.Count -gt 20) { $lines += "and $($Names.Count - 20) more" }
  $lines -join "`n"
}
