# Tests install.ps1 on Windows the way people run it (Windows PowerShell, a data folder with a space): refusals, a
# native install, an upgrade, uninstalling, and uninstalling with -Purge. For CI machines: it registers a real task.
$ErrorActionPreference = 'Continue'
$repo = Split-Path $PSScriptRoot
$data = Join-Path $env:TEMP 'wavelet test'
$port = 8790
$failed = 0

function Expect($ok, $what) {
    if ($ok) { Write-Host "PASS $what" -ForegroundColor Green } else { Write-Host "FAIL $what" -ForegroundColor Red; $script:failed++ }
}
function Run([string[]]$arguments) {
    Write-Host "`n> install.ps1 $arguments" -ForegroundColor Cyan
    & powershell -NoProfile -ExecutionPolicy Bypass -File "$repo\install.ps1" @arguments | ForEach-Object { Write-Host "  | $_"; $_ }
    $script:code = $LASTEXITCODE
}
function Health { try { Invoke-RestMethod "http://127.0.0.1:$port/api/health" -Headers $headers -TimeoutSec 3 } catch { $null } }
function Processes { @(Get-Process wavelet -ErrorAction SilentlyContinue) }
function Task { Get-ScheduledTask -TaskName Wavelet -ErrorAction SilentlyContinue }
$headers = @{}
$native = '-Mode', 'native', '-DataDir', $data, '-Port', $port, '-Yes'
$remove = '-Mode', 'uninstall', '-DataDir', $data, '-Yes'

# Nothing installed yet
Run ($remove) | Out-Null
Expect ($code -eq 0) 'uninstalling when nothing is installed is not an error'
Run ($native + '-DryRun') | Out-Null
Expect ($code -eq 0 -and -not (Task) -and -not (Test-Path "$data\wavelet.env")) 'a dry run installs nothing'
$listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, $port)
$listener.Start()
$out = Run $native
$listener.Stop()
Expect ($code -eq 1 -and "$out" -match "Can't install yet") 'refuses when the port is taken'

# Install
$out = Run ($native + '-Token')
Expect ($code -eq 0) 'installs'
$settings = Get-Content "$data\wavelet.env" -ErrorAction SilentlyContinue
$token = ("$($settings -match '^API_TOKEN=.')" -replace '^API_TOKEN=', '')
$headers = @{ Authorization = "Bearer $token" }
$first = (Health).version
Expect $first "answers (version $first)"
$status = 0
try { Invoke-WebRequest "http://127.0.0.1:$port/api/status" -UseBasicParsing | Out-Null } catch { $status = [int]$_.Exception.Response.StatusCode }
Expect ($token -and $status -eq 401) 'needs the token it generated'
$addresses = @(Get-NetTCPConnection -LocalPort $port -State Listen -ErrorAction SilentlyContinue).LocalAddress
Expect ("$addresses" -eq '127.0.0.1') "listens on this computer only ($addresses)"
Expect (Task) 'registers the scheduled task'
& "$data\bin\wavelet.exe" --config "$data\wavelet.env" status | Out-Host
Expect ($LASTEXITCODE -eq 0) 'the wavelet command works'

# Upgrade
Add-Content "$data\wavelet.env" 'AUTO_DOWNLOAD_CHATS=447700900123@s.whatsapp.net'
git -C $repo tag v99.0.0
$out = Run $native
Expect ($code -eq 0) 'upgrades'
$second = (Health).version
Expect ($second -eq '99.0.0') "the new version is running ($first -> $second)"
Expect ((Processes).Count -eq 1) "one Wavelet is running ($((Processes).Count))"
$settings = Get-Content "$data\wavelet.env"
Expect (($settings -contains "API_TOKEN=$token") -and ($settings -contains 'AUTO_DOWNLOAD_CHATS=447700900123@s.whatsapp.net')) 'an upgrade keeps the settings'

# Opting out of the token, then in again
$out = Run ($native + '-Token' + '-NoToken')
Expect ($code -eq 1) 'refuses -Token with -NoToken'
$out = Run ($native + '-NoToken')
$sent = $headers; $headers = @{}
Expect ($code -eq 0 -and (Health) -and -not ((Get-Content "$data\wavelet.env") -match '^API_TOKEN=.')) '-NoToken turns the token off'
$headers = $sent
Expect (Health) 'apps that still send the old token keep working'
$headers = @{}
$out = Run $native
Expect ($code -eq 0 -and (Health) -and "$out" -match 'API token: not required') 'no token unless asked for'
$out = Run ($native + '-Token')
$token = ("$((Get-Content "$data\wavelet.env") -match '^API_TOKEN=.')" -replace '^API_TOKEN=', '')
Expect ($code -eq 0 -and $token -and -not (Health)) '-Token turns it on again'
$headers = @{ Authorization = "Bearer $token" }
Expect (Health) 'answers with the new token'

# Crash
Processes | Stop-Process -Force
for ($i = 0; $i -lt 50 -and -not (Health); $i++) { Start-Sleep 1 }
Expect (Health) 'starts again by itself after a crash'
Get-Content "$data\wavelet.log" -Tail 15 -ErrorAction SilentlyContinue | Where-Object { $_ -match 'ERROR|WARN' }

# Uninstall
$out = Run $remove
Expect ($code -eq 0) 'uninstalls'
Expect (-not (Task) -and (Processes).Count -eq 0 -and -not (Health)) 'the task and the process are gone'
Expect ((Test-Path "$data\wavelet.db") -and (Test-Path "$data\wavelet.env")) 'uninstalling keeps the data'
$out = Run $native
Expect ($code -eq 0 -and (Health)) 'installs again on the kept data'
$out = Run ($remove + '-Purge')
Expect ($code -eq 0 -and -not (Test-Path $data)) '-Purge deletes the data folder'
Expect (-not (Task) -and (Processes).Count -eq 0) 'nothing is left running'

if ($failed) { Write-Host "$failed failed"; exit 1 }
Write-Host 'All passed'
