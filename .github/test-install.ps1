# Temporary experiment: which background start command works?
$ErrorActionPreference = 'Continue'
$env:CGO_ENABLED = '0'
$c = "$env:WINDIR\System32\conhost.exe"
go build -o "$env:TEMP\w.exe" . 2>$null
function Health { try { (Invoke-RestMethod "http://127.0.0.1:8790/api/health" -TimeoutSec 3).version } catch { 'no answer' } }
foreach ($dir in 'C:\wtest', 'C:\w test') {
    New-Item -ItemType Directory -Force "$dir\bin" | Out-Null
    Copy-Item "$env:TEMP\w.exe" "$dir\bin\wavelet.exe"
    Set-Content "$dir\wavelet.env" "DATABASE_URL=sqlite://$($dir -replace '\\','/')/wavelet.db`nMEDIA_DIR=$dir\media`nLISTEN=127.0.0.1:8790"
    Set-Content "$dir\bin\run.cmd" "@`"%~dp0wavelet.exe`" serve --config `"%~dp0..\wavelet.env`" >> `"%~dp0..\wavelet.log`" 2>&1" -Encoding ASCII
    $forms = [ordered]@{
        old = "--headless cmd.exe /c `"`"$dir\bin\wavelet.exe`" serve --config `"$dir\wavelet.env`" >> `"$dir\wavelet.log`" 2>&1`""
        script = "--headless cmd.exe /c `"$dir\bin\run.cmd`""
    }
    foreach ($f in $forms.Keys) {
        Write-Host "`n=== $f in '$dir'" -ForegroundColor Cyan
        $s = New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit ([TimeSpan]::Zero)
        Register-ScheduledTask -TaskName WTest -Action (New-ScheduledTaskAction -Execute $c -Argument $forms[$f] -WorkingDirectory $dir) -Settings $s -Force | Out-Null
        Start-ScheduledTask WTest
        Start-Sleep 12
        $ok = Health
        Write-Host "health: $ok; state $((Get-ScheduledTask WTest).State); result $((Get-ScheduledTaskInfo WTest).LastTaskResult); log lines $(@(Get-Content "$dir\wavelet.log" -ErrorAction SilentlyContinue).Count)"
        if ($ok -ne 'no answer') {
            Get-CimInstance Win32_Process | Where-Object { $_.CommandLine -match 'wavelet|run\.cmd' -and $_.Name -match 'conhost|cmd|wavelet' } | ForEach-Object { Write-Host "  $($_.ProcessId) parent $($_.ParentProcessId): $($_.CommandLine)" }
            Stop-ScheduledTask WTest; Start-Sleep 4
            Write-Host "after Stop-ScheduledTask: $(Health); processes $(@(Get-Process wavelet -ErrorAction SilentlyContinue).Count)"
            Get-Process wavelet -ErrorAction SilentlyContinue | Stop-Process -Force; Start-Sleep 2
            if ($f -eq 'script' -and $dir -match ' ') {
                Start-ScheduledTask WTest; Start-Sleep 8
                Write-Host "started again: $(Health)"
                Get-Process wavelet | Stop-Process -Force; Start-Sleep 80
                Write-Host "80 s after a crash: $(Health); state $((Get-ScheduledTask WTest).State); result $((Get-ScheduledTaskInfo WTest).LastTaskResult)"
            }
        }
        Stop-ScheduledTask WTest; Unregister-ScheduledTask WTest -Confirm:$false
        Get-Process wavelet -ErrorAction SilentlyContinue | Stop-Process -Force; Start-Sleep 2
    }
}
exit 0
