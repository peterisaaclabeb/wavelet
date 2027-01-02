<#
.SYNOPSIS
  Installs, upgrades or uninstalls Wavelet on Windows.

.DESCRIPTION
  Asks how to install (or takes -Mode), checks everything that mode needs, lists what is missing and stops,
  or installs and starts Wavelet. Running it again upgrades: settings and data are kept.

  Modes:
    docker-sqlite    Docker, SQLite database (recommended: nothing else to install)
    docker-postgres  Docker, your own PostgreSQL server
    native           No Docker: built from source with Go, runs in the background when you log in
    uninstall        Stops and removes the service (data is kept unless -Purge)

.EXAMPLE
  powershell -ExecutionPolicy Bypass -File install.ps1
.EXAMPLE
  powershell -ExecutionPolicy Bypass -File install.ps1 -Mode docker-sqlite -Yes
.EXAMPLE
  powershell -ExecutionPolicy Bypass -File install.ps1 -TelegramApiId 12345 -TelegramApiHash 0123456789abcdef0123456789abcdef
.EXAMPLE
  powershell -ExecutionPolicy Bypass -File install.ps1 -Transcribe   # Docker: transcribe voice notes on this PC
#>
param(
    [ValidateSet('', 'docker-sqlite', 'docker-postgres', 'native', 'uninstall')]
    [string]$Mode = '',
    [string]$DataDir = '',
    [int]$Port = 0,
    [string]$DatabaseUrl = '',
    [switch]$Token,   # apps must send an API token (one is generated)
    [switch]$NoToken, # they don't (the default): turns a token off again
    [switch]$Yes,     # don't ask: use the defaults
    [switch]$DryRun,  # show what would be done
    [switch]$Purge,   # with uninstall: also delete the data folder
    [string]$TelegramApiId = '',    # set up Telegram too (from my.telegram.org)
    [string]$TelegramApiHash = '',
    [switch]$Transcribe              # Docker: transcribe voice notes on this PC (whisper.cpp)
)

$ErrorActionPreference = 'Stop'
$Repo = $PSScriptRoot
$TaskName = 'Wavelet'

# ---------- helpers ----------

function Say($text, $color = 'Gray') { Write-Host $text -ForegroundColor $color }
function Fail($text) { Write-Host "error: $text" -ForegroundColor Red; exit 1 }
if ($Token -and $NoToken) { Fail 'use -Token or -NoToken, not both' }

function Ask($question, $default) {
    if ($Yes) { return $default }
    $answer = Read-Host "$question [$default]"
    if ([string]::IsNullOrWhiteSpace($answer)) { return $default }
    return $answer.Trim()
}

function Confirm-Step($question, $defaultYes = $true) {
    if ($Yes) { return $defaultYes }
    $hint = 'Y/n'
    if (-not $defaultYes) { $hint = 'y/N' }
    $answer = Read-Host "$question [$hint]"
    if ([string]::IsNullOrWhiteSpace($answer)) { return $defaultYes }
    return $answer.Trim().ToLower().StartsWith('y')
}

# Runs docker, go or git. Windows PowerShell turns their progress output (stderr) into errors, so let it through.
function Invoke-Native([scriptblock]$command) {
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $command } finally { $ErrorActionPreference = $saved }
}

function Invoke-Step($description, [scriptblock]$action) {
    if ($DryRun) { Say "  would: $description" 'DarkYellow'; return }
    Say "  $description"
    & $action
}

# Reads KEY=value lines (wavelet.env, .env) into a hashtable.
function Read-EnvFile($path) {
    $values = @{}
    if (Test-Path $path) {
        foreach ($line in Get-Content $path) {
            if ($line -match '^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$') { $values[$Matches[1]] = $Matches[2].Trim() }
        }
    }
    return $values
}

# Sets KEY=value lines in a file, keeping every other line (and comments) as they are.
function Set-EnvValues($path, [hashtable]$values) {
    $lines = @()
    if (Test-Path $path) { $lines = @(Get-Content $path) }
    foreach ($key in $values.Keys) {
        $found = $false
        for ($i = 0; $i -lt $lines.Count; $i++) {
            if ($lines[$i] -match "^\s*$key\s*=") { $lines[$i] = "$key=$($values[$key])"; $found = $true }
        }
        if (-not $found) { $lines += "$key=$($values[$key])" }
    }
    $utf8 = New-Object System.Text.UTF8Encoding($false)  # no BOM: Docker reads these files
    [System.IO.File]::WriteAllText($path, (($lines -join "`n") + "`n"), $utf8)
}

function Test-TcpPort($hostName, $portNumber) {
    $client = New-Object System.Net.Sockets.TcpClient
    try {
        $task = $client.ConnectAsync($hostName, $portNumber)
        return ($task.Wait(3000) -and $client.Connected)
    } catch { return $false } finally { $client.Close() }
}

function Get-Health($portNumber, $apiToken) {
    try {
        $headers = @{}
        if ($apiToken) { $headers['Authorization'] = "Bearer $apiToken" }
        return Invoke-RestMethod -Uri "http://127.0.0.1:$portNumber/api/health" -Headers $headers -TimeoutSec 3
    } catch { return $null }
}

function New-Token {
    $bytes = New-Object byte[] 24
    [System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
    return ([Convert]::ToBase64String($bytes)).Replace('+', '-').Replace('/', '_').TrimEnd('=')
}

# Stops the native Wavelet in $DataDir. Stopping its scheduled task isn't enough: the programs it started keep running.
function Stop-Native {
    Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue
    $bin = (Join-Path $DataDir 'bin') + '\'
    foreach ($p in @(Get-CimInstance Win32_Process -Filter "Name = 'cmd.exe'")) {
        if ("$($p.CommandLine)".Contains("${bin}run.cmd")) { Invoke-Native { taskkill /T /F /PID $p.ProcessId *> $null } }
    }
    $left = @(Get-Process wavelet -ErrorAction SilentlyContinue | Where-Object { "$($_.Path)".StartsWith($bin, 'OrdinalIgnoreCase') })
    if ($left) { $left | Stop-Process -Force -ErrorAction SilentlyContinue; $left | Wait-Process -Timeout 15 -ErrorAction SilentlyContinue }
}

# ---------- what is there already ----------

foreach ($f in 'compose.yaml', 'Dockerfile', 'go.mod', 'wavelet.env.example') {
    if (-not (Test-Path (Join-Path $Repo $f))) { Fail "run this from the Wavelet folder ($f is missing next to install.ps1)" }
}
$repoEnvPath = Join-Path $Repo '.env'
$repoEnv = Read-EnvFile $repoEnvPath

Say ''
Say 'Wavelet installer' 'Cyan'
Say ''

if (-not $Mode) {
    Say 'How do you want to install Wavelet?'
    Say '  1) Docker, SQLite      recommended: nothing else to install'
    Say '  2) Docker, PostgreSQL  use your own PostgreSQL server'
    Say '  3) Native              no Docker: built with Go, runs in the background when you log in'
    Say '  4) Uninstall'
    $choice = Ask 'Choose' '1'
    switch ($choice) {
        '1' { $Mode = 'docker-sqlite' }
        '2' { $Mode = 'docker-postgres' }
        '3' { $Mode = 'native' }
        '4' { $Mode = 'uninstall' }
        default { Fail "unknown choice '$choice'" }
    }
}
$docker = $Mode -like 'docker-*'

if (-not $DataDir) {
    $default = Join-Path $HOME '.wavelet'
    if ($repoEnv['WAVELET_DATA_DIR']) { $default = $repoEnv['WAVELET_DATA_DIR'] -replace '/', '\' }
    if ($Mode -eq 'uninstall') { $DataDir = $default } else { $DataDir = Ask 'Data folder (settings, database, media)' $default }
}
$DataDir = [System.IO.Path]::GetFullPath($DataDir)
$envPath = Join-Path $DataDir 'wavelet.env'
$existing = Test-Path $envPath
$settings = Read-EnvFile $envPath

if (-not $Port) {
    $default = '8780'
    if ($repoEnv['WAVELET_PORT']) { $default = $repoEnv['WAVELET_PORT'] }
    if ($settings['LISTEN'] -match ':(\d+)$') { $default = $Matches[1] }
    if ($Mode -eq 'uninstall') { $Port = [int]$default } else { $Port = [int](Ask 'Local port' $default) }
}
$apiToken = $settings['API_TOKEN']

# ---------- uninstall ----------

if ($Mode -eq 'uninstall') {
    $health = Get-Health $Port $apiToken
    if ($health) {
        $accounts = @()
        try {
            $headers = @{}
            if ($apiToken) { $headers['Authorization'] = "Bearer $apiToken" }
            $accounts = @(Invoke-RestMethod -Uri "http://127.0.0.1:$Port/api/accounts" -Headers $headers | Where-Object { $_.linked })
        } catch { }
        if ($accounts.Count -gt 0 -and (Confirm-Step "Unlink $($accounts.Count) account(s) so they leave Linked devices on the phones?" $true)) {
            foreach ($a in $accounts) {
                Invoke-Step "unlink $($a.account)" {
                    Invoke-RestMethod -Method Delete -Uri "http://127.0.0.1:$Port/api/accounts/$($a.account)" -Headers $headers | Out-Null
                }
            }
        }
    }
    if (Get-Command docker -ErrorAction SilentlyContinue) {
        Push-Location $Repo
        try {
            $running = Invoke-Native { docker compose ps -q 2>$null }
            if ($running) { Invoke-Step 'stop and remove the Docker container' { Invoke-Native { docker compose down } } }
        } finally { Pop-Location }
    }
    if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) {
        Invoke-Step "remove the scheduled task '$TaskName'" {
            Stop-Native
            Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
        }
    }
    if ($Purge) {
        Say "This deletes ${DataDir}: settings, database, WhatsApp device keys and media." 'Yellow'
        $typed = 'delete'
        if (-not $Yes) { $typed = Read-Host "Type 'delete' to confirm" }
        if ($typed -eq 'delete') { Invoke-Step "delete $DataDir" {
                for ($i = 1; Test-Path -LiteralPath $DataDir; $i++) {  # Windows can hold files for a moment after a program stops
                    try { Remove-Item -LiteralPath $DataDir -Recurse -Force } catch { if ($i -ge 10) { throw }; Start-Sleep -Seconds 1 }
                }
            }
        } else { Say 'Data kept.' }
    } else {
        Say "Data kept in $DataDir (run with -Purge to delete it)."
    }
    Say 'Uninstalled.' 'Green'
    exit 0
}

# ---------- PostgreSQL address ----------

if ($Mode -eq 'docker-postgres') {
    if (-not $DatabaseUrl -and $settings['DATABASE_URL'] -like 'postgres*') { $DatabaseUrl = $settings['DATABASE_URL'] }
    if (-not $DatabaseUrl) {
        Say 'PostgreSQL: create a database and user first, e.g.'
        Say "  CREATE ROLE wavelet LOGIN PASSWORD 'choose-a-password'; CREATE DATABASE wavelet OWNER wavelet;" 'DarkGray'
        Say 'From inside Docker your computer is host.docker.internal.' 'DarkGray'
        $DatabaseUrl = Ask 'DATABASE_URL' 'postgres://wavelet:PASSWORD@host.docker.internal:5432/wavelet?sslmode=disable'
    }
}

# ---------- Telegram ----------

if (-not $TelegramApiId) { $TelegramApiId = "$($settings['TELEGRAM_API_ID'])" }
if (-not $TelegramApiHash) { $TelegramApiHash = "$($settings['TELEGRAM_API_HASH'])" }
if (-not $TelegramApiId -and -not $TelegramApiHash -and -not $Yes -and
    (Confirm-Step 'Set up Telegram too? (needs your own API ID from my.telegram.org)' $false)) {
    Say "On https://my.telegram.org, log in, open 'API development tools' and create an app (any name)." 'DarkGray'
    $TelegramApiId = Ask 'api_id' ''
    $secure = Read-Host 'api_hash (not shown)' -AsSecureString
    $TelegramApiHash = [System.Net.NetworkCredential]::new('', $secure).Password.Trim()
}
$telegram = [bool]($TelegramApiId -or $TelegramApiHash)

# ---------- voice-note transcription (Docker) ----------

$transcribe = [bool]$Transcribe
if ($docker -and $Mode -ne 'uninstall') {
    if ($settings['TRANSCRIBE_URL']) { $transcribe = $true }
    if (-not $transcribe -and -not $Yes -and (Confirm-Step 'Transcribe voice notes on this machine? (downloads a ~550 MB speech model; about 30 s of CPU per voice note)' $false)) { $transcribe = $true }
}

# ---------- API token (off unless asked for) ----------

$useToken = [bool]$Token
if (-not $Token -and -not $NoToken -and -not $apiToken -and -not $Yes -and
    (Confirm-Step 'Require an API token? (only apps you give it to can use Wavelet; without it, any program on this computer can)' $false)) {
    $useToken = $true
}

# ---------- checks ----------

$problems = New-Object System.Collections.ArrayList
function Check($ok, $what, $fix) {
    if ($ok) { Say "  [ok]   $what" 'Green' } else { Say "  [fail] $what" 'Red'; [void]$problems.Add("$what -> $fix") }
}

Say ''
Say "Checking what '$Mode' needs:"

# The data folder must be writable.
$writable = $false
try {
    New-Item -ItemType Directory -Force -Path $DataDir | Out-Null
    $probe = Join-Path $DataDir ".write-test-$PID"
    Set-Content -Path $probe -Value 'x'
    Remove-Item $probe
    $writable = $true
} catch { }
Check $writable "data folder $DataDir is writable" 'choose another folder with -DataDir'

# The port must be free, or already used by this Wavelet (an upgrade).
$health = Get-Health $Port $apiToken
$listening = $false
try { $listening = [bool](Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction Stop) } catch { }
Check ((-not $listening) -or $health) "port $Port is free (or used by Wavelet)" "stop what uses port $Port, or choose another with -Port"

if ($docker) {
    $hasDocker = [bool](Get-Command docker -ErrorAction SilentlyContinue)
    Check $hasDocker 'Docker is installed' 'install Docker Desktop: https://docs.docker.com/desktop/setup/install/windows-install/'
    if ($hasDocker) {
        Invoke-Native { docker info *> $null }
        Check ($LASTEXITCODE -eq 0) 'Docker is running' 'start Docker Desktop and wait until it says it is running'
        Invoke-Native { docker compose version *> $null }
        Check ($LASTEXITCODE -eq 0) 'Docker Compose v2 is available' 'update Docker Desktop (it includes "docker compose")'
    }
    if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) {
        Check $false 'no native Wavelet is installed' 'run: install.ps1 -Mode uninstall (keeps your data), then install again'
    }
}

if ($Mode -eq 'docker-postgres') {
    $urlOk = $DatabaseUrl -match '^postgres(ql)?://[^:/@]+(:[^@]*)?@([^:/?]+)(:(\d+))?/[^?]+'
    Check ($urlOk -and $DatabaseUrl -notmatch 'PASSWORD@') 'DATABASE_URL is a complete postgres:// address' 'use postgres://user:password@host:5432/database?sslmode=disable'
    if ($urlOk) {
        $pgHost = $Matches[3]
        $pgPort = 5432
        if ($Matches[5]) { $pgPort = [int]$Matches[5] }
        $probeHost = $pgHost
        if ($pgHost -eq 'host.docker.internal') { $probeHost = '127.0.0.1' }
        Check (Test-TcpPort $probeHost $pgPort) "PostgreSQL answers on ${probeHost}:$pgPort" 'start PostgreSQL, or check the host and port (and pg_hba.conf for the Docker network)'
    }
}

if ($Mode -eq 'native') {
    $need = ((Get-Content (Join-Path $Repo 'go.mod') | Where-Object { $_ -match '^go \d' }) -replace '^go ', '').Trim()
    $goCmd = Get-Command go -ErrorAction SilentlyContinue
    $goOk = $false
    $have = 'none'
    if ($goCmd) {
        $have = ((Invoke-Native { go env GOVERSION }) -replace '^go', '').Trim()
        try { $goOk = [version]($have -replace '[^0-9.].*$', '') -ge [version]$need } catch { }
    }
    Check $goOk "Go $need or newer (found: $have)" 'install Go: https://go.dev/dl/'
    Check ([bool](Get-Command Register-ScheduledTask -ErrorAction SilentlyContinue)) 'Task Scheduler is available' 'Windows Task Scheduler is needed to run Wavelet in the background'
    Check (Test-Path "$env:WINDIR\System32\conhost.exe") 'conhost.exe can run Wavelet without a window' 'Windows 10 or newer is needed'
    $dbUrl = $settings['DATABASE_URL']
    Check (-not ($dbUrl -like '*host.docker.internal*')) 'DATABASE_URL works outside Docker' "in $envPath change host.docker.internal to localhost"
    $running = $null
    $dockerData = ''
    if ($repoEnv['WAVELET_DATA_DIR']) { $dockerData = [System.IO.Path]::GetFullPath(($repoEnv['WAVELET_DATA_DIR'] -replace '/', '\')) }
    if ($dockerData -eq $DataDir -and (Get-Command docker -ErrorAction SilentlyContinue)) {
        $running = Invoke-Native { docker compose -f (Join-Path $Repo 'compose.yaml') ps -q 2>$null }
    }
    Check (-not $running) 'the Docker Wavelet using this data folder is not running' 'run: install.ps1 -Mode uninstall (keeps your data), then install again'
}

if ($telegram) {
    Check (($TelegramApiId -match '^\d+$') -and ($TelegramApiHash -match '^[0-9a-fA-F]{32}$')) 'Telegram API ID and hash look right' 'api_id is a number and api_hash 32 letters and digits, as my.telegram.org shows them'
}

if ($problems.Count -gt 0) {
    Say ''
    Say "Can't install yet. Fix these, then run the installer again:" 'Red'
    foreach ($p in $problems) { Say "  - $p" 'Red' }
    exit 1
}

# ---------- plan ----------

$version = 'dev'
try {
    $described = Invoke-Native { git -C $Repo describe --always --tags --dirty 2>$null }
    if ($described) { $version = "$described".Trim() -replace '^v(?=\d)', '' }  # 0.1.0, as in the released binaries
} catch { }
$binDir = Join-Path $DataDir 'bin'
$exe = Join-Path $binDir 'wavelet.exe'
$logFile = Join-Path $DataDir 'wavelet.log'

Say ''
Say 'Ready to install:' 'Cyan'
Say "  mode:     $Mode"
Say "  data:     $DataDir$(if ($existing) { '  (existing settings are kept)' })"
Say "  address:  http://127.0.0.1:$Port  (HTTP API /api, MCP /mcp)"
Say "  version:  $version"
if (-not (Confirm-Step 'Install now?' $true)) { Say 'Nothing was changed.'; exit 0 }
Say ''

# ---------- settings ----------

if (-not $existing) {
    Invoke-Step "create $envPath" { Copy-Item (Join-Path $Repo 'wavelet.env.example') $envPath }
}
$newSettings = @{}
if ($Mode -eq 'docker-postgres') { $newSettings['DATABASE_URL'] = $DatabaseUrl }
if ($Mode -eq 'docker-sqlite' -and $settings['DATABASE_URL'] -like 'postgres*') {
    Say "  note: $envPath uses PostgreSQL; keeping it (edit DATABASE_URL to switch)" 'Yellow'
}
if ($docker) {
    if (-not $settings['HOST_MEDIA_DIR']) { $newSettings['HOST_MEDIA_DIR'] = Join-Path $DataDir 'media' }
} else {
    if (-not $settings['DATABASE_URL']) { $newSettings['DATABASE_URL'] = 'sqlite://' + ((Join-Path $DataDir 'wavelet.db') -replace '\\', '/') }
    $newSettings['MEDIA_DIR'] = Join-Path $DataDir 'media'
    $newSettings['HOST_MEDIA_DIR'] = ''
    $newSettings['LISTEN'] = "127.0.0.1:$Port"  # local only: without Docker nothing else guards the port
}
if ($telegram -and $settings['TELEGRAM_API_ID'] -ne $TelegramApiId) { $newSettings['TELEGRAM_API_ID'] = $TelegramApiId }
if ($telegram -and $settings['TELEGRAM_API_HASH'] -ne $TelegramApiHash) { $newSettings['TELEGRAM_API_HASH'] = $TelegramApiHash }
if ($docker -and $transcribe -and -not $settings['TRANSCRIBE_URL']) { $newSettings['TRANSCRIBE_URL'] = 'http://whisper:8080/inference' }
if ($useToken -and -not $apiToken) { $apiToken = New-Token; $newSettings['API_TOKEN'] = $apiToken }
if ($NoToken -and $apiToken) { $apiToken = ''; $newSettings['API_TOKEN'] = '' }
if ($newSettings.Count -gt 0) { Invoke-Step "update settings in $envPath" { Set-EnvValues $envPath $newSettings } }

# ---------- install ----------

if ($docker) {
    $composeValues = @{ WAVELET_DATA_DIR = ($DataDir -replace '\\', '/'); WAVELET_PORT = "$Port"; WAVELET_VERSION = $version }
    if ($transcribe) { $composeValues['COMPOSE_PROFILES'] = 'transcribe' }
    Invoke-Step "write $repoEnvPath" { Set-EnvValues $repoEnvPath $composeValues }
    Invoke-Step 'build and start the container (the first build takes a few minutes)' {
        Push-Location $Repo
        try {
            Invoke-Native { docker compose up -d --build }
            if ($LASTEXITCODE -ne 0) { Fail 'docker compose failed (see above)' }
        } finally { Pop-Location }
    }
} else {
    Invoke-Step "build $exe" {
        New-Item -ItemType Directory -Force -Path $binDir | Out-Null
        Push-Location $Repo
        try {
            $env:CGO_ENABLED = '0'
            Invoke-Native { go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$exe.new" . }
            if ($LASTEXITCODE -ne 0) { Fail 'go build failed (see above)' }
        } finally { Pop-Location }
    }
    Invoke-Step "register the scheduled task '$TaskName' (starts when you log in, restarts if it stops)" {
        Stop-Native
        if (Get-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue) {
            Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false
        }
        Move-Item -LiteralPath "$exe.new" -Destination $exe -Force
        # A script, because conhost drops the quotes of a longer command (folders with a space), and because it hides
        # Wavelet's exit code from Task Scheduler, which then never restarts it. ping is the wait: timeout needs a console.
        $runCmd = Join-Path $binDir 'run.cmd'
        Set-Content -LiteralPath $runCmd -Encoding ASCII -Value @(
            '@echo off'
            ':run'
            '"%~dp0wavelet.exe" serve --config "%~dp0..\wavelet.env" >> "%~dp0..\wavelet.log" 2>&1'
            'ping -n 31 127.0.0.1 >nul'
            'goto run')
        $action = New-ScheduledTaskAction -Execute "$env:WINDIR\System32\conhost.exe" -Argument "--headless cmd.exe /c `"$runCmd`"" -WorkingDirectory $DataDir
        $trigger = New-ScheduledTaskTrigger -AtLogOn -User "$env:USERDOMAIN\$env:USERNAME"
        $taskSettings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable `
            -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit ([TimeSpan]::Zero)
        Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Settings $taskSettings `
            -Description 'Wavelet: self-hosted WhatsApp connector' | Out-Null
        Start-ScheduledTask -TaskName $TaskName
    }
}

if ($DryRun) { Say ''; Say 'Dry run: nothing was changed.' 'DarkYellow'; exit 0 }

# ---------- wait until it answers ----------

$health = $null
for ($i = 0; $i -lt 45 -and -not $health; $i++) { Start-Sleep -Seconds 2; $health = Get-Health $Port $apiToken }
if (-not $health) {
    if ($docker) { Fail "Wavelet didn't answer on port $Port. See: docker compose logs wavelet" }
    Fail "Wavelet didn't answer on port $Port. See: $logFile"
}
Say ''
Say "Wavelet $($health.version) is running on http://127.0.0.1:$Port" 'Green'
if ($useToken) { Say "API token (also in $envPath): $apiToken" 'Yellow' }
elseif ($apiToken) { Say "API token: required (it is in $envPath; -NoToken turns it off)" }
else { Say 'API token: not required (-Token turns it on)' }

if ($docker) {
    $cli = 'docker compose exec wavelet wavelet'
} else {
    $cli = "& `"$exe`" --config `"$envPath`""
}
Say ''
Say 'Manage it with:'
Say "  $cli status          accounts and their state"
Say "  $cli link <number>   link a WhatsApp number"
if ($telegram) { Say "  $cli link --telegram link a Telegram account (QR code, or add a number for a login code)" }
Say "  $cli unlink <number> remove one"
Say "  or the HTTP API: http://127.0.0.1:$Port/api/accounts (see README)"
$header = ''
if ($useToken) { $header = " --header `"Authorization: Bearer $apiToken`"" } elseif ($apiToken) { $header = ' --header "Authorization: Bearer <API token>"' }
Say "Claude Code: claude mcp add --transport http wavelet http://127.0.0.1:$Port/mcp -s user$header"

if (-not $Yes -and (Confirm-Step 'Link a WhatsApp number now?' $true)) {
    if ($docker) {
        Push-Location $Repo
        try { Invoke-Native { docker compose exec wavelet wavelet link } } finally { Pop-Location }
    } else {
        & $exe --config $envPath link
    }
}
if (-not $Yes -and $telegram -and (Confirm-Step 'Link a Telegram account now?' $true)) {
    if ($docker) {
        Push-Location $Repo
        try { Invoke-Native { docker compose exec wavelet wavelet link --telegram } } finally { Pop-Location }
    } else {
        & $exe --config $envPath link --telegram
    }
}
