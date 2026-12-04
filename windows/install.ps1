<#
.SYNOPSIS
  Installs, updates, pairs or removes the WhatsApp MCP server on Windows, for the current user.

.DESCRIPTION
  No administrator rights needed. Everything lives in %LOCALAPPDATA%\WhatsAppMCP:
    versions\<tag>   one folder per release (bridge, MCP server, this script)
    active-version   the tag in use; Claude's config and the tasks point at its folder
    install.ps1      a copy of the active version's script, for the commands below
    data             session, messages, token, logs (kept across updates)

  install.ps1                    install or repair, then keep the latest release
  install.ps1 -Phone +33612345678  show a code to link WhatsApp (Linked devices > Link with phone number)
  install.ps1 -Status            say whether WhatsApp is linked and connected
  install.ps1 -Update            install the latest release if newer (run daily by a scheduled task)
  install.ps1 -Uninstall         remove tasks and Claude entries; keeps data unless -RemoveData
#>
[CmdletBinding()]
param(
    [string]$Phone,
    [switch]$Status,
    [switch]$Update,
    [switch]$Uninstall,
    [switch]$RemoveData,
    [string]$ZipPath,
    [string]$Repo = 'Monsieur-Loulou/whatsapp-mcp'
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Root = Join-Path $env:LOCALAPPDATA 'WhatsAppMCP'
$Versions = Join-Path $Root 'versions'
$ActiveFile = Join-Path $Root 'active-version'
$RootScript = Join-Path $Root 'install.ps1'
$Data = Join-Path $Root 'data'
$Store = Join-Path $Data 'store'
$TokenFile = Join-Path $Data 'auth\token'
$Outbox = Join-Path $Data 'outbox'
$Logs = Join-Path $Data 'logs'
$PairRequest = Join-Path $Data 'pairing-request'
$PairCode = Join-Path $Data 'pairing-code'
$BridgeTask = 'WhatsApp MCP bridge'
$UpdateTask = 'WhatsApp MCP update'
$AssetName = 'whatsapp-mcp-windows-x64.zip'
$Utf8NoBom = New-Object System.Text.UTF8Encoding($false)
# Keep uv's Python and cache inside the install folder, so uninstalling removes them.
$env:UV_PYTHON_INSTALL_DIR = Join-Path $Root 'runtime\python'
$env:UV_CACHE_DIR = Join-Path $Root 'runtime\cache'

function Write-Step($Text) { Write-Host "==> $Text" }

function Write-Utf8File($Path, $Text) {
    [IO.File]::WriteAllText($Path, $Text, $Utf8NoBom)
}

function Assert-SmartAppControlOff {
    $state = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\CI\Policy' -Name VerifiedAndReputablePolicyState -ErrorAction SilentlyContinue).VerifiedAndReputablePolicyState
    if ($state -eq 1) {
        throw 'Smart App Control is on and will block the unsigned WhatsApp bridge. Turn it off in Windows Security > App & browser control > Smart App Control, then run this again.'
    }
}

function Get-LatestRelease {
    $release = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -Headers @{ 'User-Agent' = 'whatsapp-mcp-installer' }
    $asset = $release.assets | Where-Object { $_.name -eq $AssetName } | Select-Object -First 1
    if (-not $asset) { throw "Release $($release.tag_name) has no $AssetName" }
    [pscustomobject]@{ Tag = $release.tag_name; Url = $asset.browser_download_url }
}

function Get-ReleaseNumber($Tag) {
    # Release tags read v<date>-<run number>: only a higher run number is newer.
    # A local test install (local-<time>) counts as 0, so the next release replaces it.
    if ($Tag -match '^v[\d.]+-(\d+)$') { return [long]$Matches[1] }
    return 0
}

function Get-CurrentTag {
    if (Test-Path $ActiveFile) { return (Get-Content $ActiveFile -Raw).Trim() }
    return $null
}

function Get-CurrentTarget {
    $tag = Get-CurrentTag
    if (-not $tag) { return $null }
    $target = Join-Path $Versions $tag
    if (Test-Path $target) { return $target }
    return $null
}

function Get-Token {
    (Get-Content $TokenFile -Raw).Trim()
}

function Invoke-BridgeStatus {
    try {
        $headers = @{ Authorization = "Bearer $(Get-Token)" }
        return Invoke-RestMethod -Method Post -Uri 'http://127.0.0.1:8081/api/status' -Headers $headers -ContentType 'application/json' -Body '{}' -TimeoutSec 5
    } catch {
        return $null
    }
}

function Stop-Bridge {
    if (Get-ScheduledTask -TaskName $BridgeTask -ErrorAction SilentlyContinue) {
        Stop-ScheduledTask -TaskName $BridgeTask -ErrorAction SilentlyContinue
    }
    Get-Process -Name 'whatsapp-bridge' -ErrorAction SilentlyContinue | Where-Object {
        $_.Path -and $_.Path.StartsWith($Root, [StringComparison]::OrdinalIgnoreCase)
    } | Stop-Process -Force -ErrorAction SilentlyContinue
    Start-Sleep -Seconds 2
}

function Start-Bridge {
    Start-ScheduledTask -TaskName $BridgeTask
}

function Initialize-Data {
    foreach ($dir in @($Versions, $Data, $Store, (Split-Path $TokenFile), $Outbox, $Logs)) {
        New-Item -ItemType Directory -Force -Path $dir | Out-Null
    }
    if (-not (Test-Path $TokenFile)) {
        $bytes = New-Object byte[] 32
        [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
        Write-Utf8File $TokenFile (($bytes | ForEach-Object { $_.ToString('x2') }) -join '')
    }
    $envText = @(
        "WHATSAPP_AUTH_TOKEN_FILE=$TokenFile",
        "WHATSAPP_MEDIA_ROOT=$Outbox",
        "WHATSAPP_LOG_FILE=$(Join-Path $Logs 'bridge.log')",
        "WHATSAPP_PAIRING_REQUEST_FILE=$PairRequest",
        "WHATSAPP_PAIRING_CODE_FILE=$PairCode"
    ) -join "`r`n"
    Write-Utf8File (Join-Path $Data 'bridge.env') $envText
}

function Install-Version($Tag, $Url) {
    $target = Join-Path $Versions $Tag
    $ready = Join-Path $target '.ready'
    if (Test-Path $ready) { return $target }
    if (Test-Path $target) { Remove-Item $target -Recurse -Force }
    $zip = Join-Path $env:TEMP "whatsapp-mcp-$Tag.zip"
    if ($ZipPath) {
        Copy-Item $ZipPath $zip -Force
    } else {
        Write-Step "Downloading $Tag"
        Invoke-WebRequest -Uri $Url -OutFile $zip -UseBasicParsing
    }
    Expand-Archive -Path $zip -DestinationPath $target -Force
    Remove-Item $zip -Force
    Write-Step 'Installing Python and the MCP server dependencies'
    $uv = Join-Path $target 'uv.exe'
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        & $uv sync --frozen --no-dev --project (Join-Path $target 'server') --python-preference only-managed --quiet 2>&1 | ForEach-Object { "$_" } | Out-Host
    } finally {
        $ErrorActionPreference = $saved
    }
    if ($LASTEXITCODE -ne 0) { throw "uv sync failed with code $LASTEXITCODE" }
    Write-Utf8File $ready $Tag
    return $target
}

function Set-Current($Target) {
    # No junction: Windows refuses to traverse one made by a non-elevated process
    # from an elevated one ("untrusted mount point"). Plain paths and a tag file instead.
    Copy-Item (Join-Path $Target 'install.ps1') $RootScript -Force
    Write-Utf8File $ActiveFile (Split-Path $Target -Leaf)
}

function Register-Tasks($Target) {
    $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
        -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -StartWhenAvailable
    # The real account name: $env:USERDOMAIN reads WORKGROUP in some sessions (SSH).
    $user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
    $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited

    # Started at logon, then every 5 minutes: a stopped bridge comes back, a running one is left alone.
    $logon = New-ScheduledTaskTrigger -AtLogOn -User $user
    $repeat = New-ScheduledTaskTrigger -Once -At (Get-Date).AddMinutes(1) -RepetitionInterval (New-TimeSpan -Minutes 5)
    $bridge = New-ScheduledTaskAction -Execute (Join-Path $Target 'whatsapp-bridge.exe') -WorkingDirectory $Data
    Register-ScheduledTask -TaskName $BridgeTask -Action $bridge -Trigger @($logon, $repeat) -Settings $settings -Principal $principal -Force | Out-Null

    $daily = New-ScheduledTaskTrigger -Daily -At '12:30'
    $updateArgs = "-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$RootScript`" -Update"
    $updater = New-ScheduledTaskAction -Execute 'powershell.exe' -Argument $updateArgs
    Register-ScheduledTask -TaskName $UpdateTask -Action $updater -Trigger $daily -Settings $settings -Principal $principal -Force | Out-Null
}

function Get-ServerEntry($Target) {
    [ordered]@{
        command = (Join-Path $Target 'server\.venv\Scripts\python.exe')
        args    = @((Join-Path $Target 'server\main.py'))
        env     = [ordered]@{
            WHATSAPP_AUTH_TOKEN_FILE  = $TokenFile
            WHATSAPP_MESSAGES_DB_PATH = (Join-Path $Store 'messages.db')
            WHATSAPP_MEDIA_ROOT       = $Outbox
            PYTHONUTF8                = '1'
        }
    }
}

function Get-ClaudeConfigFiles {
    # Claude desktop reads %APPDATA%\Claude. An MSIX install may keep its own copy in its
    # package folder: update that copy only when it exists. Creating that folder makes the
    # app move all its data there, so never create it.
    $files = @()
    Get-ChildItem (Join-Path $env:LOCALAPPDATA 'Packages') -Directory -Filter 'Claude_*' -ErrorAction SilentlyContinue | ForEach-Object {
        $file = Join-Path $_.FullName 'LocalCache\Roaming\Claude\claude_desktop_config.json'
        if (Test-Path $file) { $files += $file }
    }
    $files += Join-Path $env:APPDATA 'Claude\claude_desktop_config.json'
    $files
}

function Update-ClaudeDesktopConfig($Target, [switch]$Remove) {
    $changed = $false
    foreach ($file in Get-ClaudeConfigFiles) {
        $config = [pscustomobject]@{}
        if (Test-Path $file) {
            $raw = [IO.File]::ReadAllText($file)
            if ($raw.Trim()) { $config = $raw | ConvertFrom-Json }
        } elseif ($Remove) {
            continue
        } else {
            New-Item -ItemType Directory -Force -Path (Split-Path $file) | Out-Null
        }
        if (-not ($config.PSObject.Properties.Name -contains 'mcpServers')) {
            if ($Remove) { continue }
            $config | Add-Member -NotePropertyName mcpServers -NotePropertyValue ([pscustomobject]@{})
        }
        $servers = $config.mcpServers
        $before = ($servers.whatsapp | ConvertTo-Json -Depth 32 -Compress)
        if ($Remove) {
            if (-not ($servers.PSObject.Properties.Name -contains 'whatsapp')) { continue }
            $servers.PSObject.Properties.Remove('whatsapp')
        } else {
            $entry = [pscustomobject](Get-ServerEntry $Target)
            if ($before -eq ($entry | ConvertTo-Json -Depth 32 -Compress)) { continue }
            $servers | Add-Member -NotePropertyName whatsapp -NotePropertyValue $entry -Force
        }
        if (Test-Path $file) { Copy-Item $file "$file.whatsapp-mcp.bak" -Force }
        Write-Utf8File $file ($config | ConvertTo-Json -Depth 32)
        Write-Step "Updated $file"
        $changed = $true
    }
    return $changed
}

function Update-ClaudeCode($Target, [switch]$Remove) {
    $claude = Get-Command claude -ErrorAction SilentlyContinue
    if (-not $claude) { return }
    # Windows PowerShell turns a native command's stderr into a terminating error under 'Stop'.
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        & $claude.Source mcp remove whatsapp -s user 2>&1 | Out-Null
        if ($Remove) { return }
        $entry = Get-ServerEntry $Target
        $envArgs = @()
        foreach ($key in $entry.env.Keys) { $envArgs += @('-e', "$key=$($entry.env[$key])") }
        & $claude.Source mcp add whatsapp -s user @envArgs -- $entry.command $entry.args[0] 2>&1 | Out-Null
        if ($LASTEXITCODE -eq 0) { Write-Step 'Added the whatsapp server to Claude Code' }
        else { Write-Host 'Could not add the server to Claude Code; Claude desktop is configured.' }
    } finally {
        $ErrorActionPreference = $saved
    }
}

function Test-VersionInUse($Dir) {
    # A running program's file cannot be opened for exclusive write: an open Claude
    # window keeps running the version it started with until it restarts.
    foreach ($exe in @('server\.venv\Scripts\python.exe', 'whatsapp-bridge.exe')) {
        $path = Join-Path $Dir $exe
        if (-not (Test-Path $path)) { continue }
        try { ([IO.File]::Open($path, 'Open', 'ReadWrite', 'None')).Close() } catch { return $true }
    }
    return $false
}

function Remove-OldVersions {
    $keep = Get-CurrentTarget
    Get-ChildItem $Versions -Directory | Where-Object { $_.FullName -ne $keep } | ForEach-Object {
        # A version an open Claude window still runs stays whole until a later run.
        if (-not (Test-VersionInUse $_.FullName)) { Remove-Item $_.FullName -Recurse -Force -ErrorAction SilentlyContinue }
    }
}

function Wait-BridgeStatus($Seconds) {
    # The bridge serves its API only once connected, after fetching WhatsApp's version.
    $deadline = (Get-Date).AddSeconds($Seconds)
    do {
        $state = Invoke-BridgeStatus
        if ($state -and $state.connected) { return $state }
        Start-Sleep -Seconds 3
    } while ((Get-Date) -lt $deadline)
    return $state
}

function Show-Status {
    $state = Invoke-BridgeStatus
    if (-not $state) {
        Start-Bridge
        $state = Wait-BridgeStatus 45
    }
    if ($state -and $state.connected) {
        Write-Host "WhatsApp is linked and connected ($($state.own_jid))."
        return $true
    }
    if ($state -and -not $state.paired) {
        Write-Host 'WhatsApp is no longer linked (the device was removed on the phone). Link it again with: install.ps1 -Phone <number with country code>'
    } elseif ($state) {
        Write-Host 'WhatsApp is linked but not connected. Check the internet connection and try again in a few minutes.'
    } else {
        Write-Host 'WhatsApp is not linked yet, or not connected. Link it with: install.ps1 -Phone <number with country code>'
    }
    return $false
}

function Request-PairingCode {
    $digits = ($Phone -replace '[^0-9]', '')
    if ($digits.Length -lt 7 -or $digits.StartsWith('0')) {
        throw 'Give the phone number in international format, with the country code and no leading 0, e.g. +33612345678.'
    }
    if ((Invoke-BridgeStatus).connected) { Write-Host 'WhatsApp is already linked.'; return }
    Stop-Bridge
    Remove-Item $PairCode -Force -ErrorAction SilentlyContinue
    try {
        Write-Utf8File $PairRequest $digits
        Start-Bridge
        $deadline = (Get-Date).AddSeconds(60)
        while ((Get-Date) -lt $deadline -and -not (Test-Path $PairCode)) { Start-Sleep -Seconds 1 }
    } finally {
        Remove-Item $PairRequest -Force -ErrorAction SilentlyContinue
    }
    if (-not (Test-Path $PairCode)) { throw 'No pairing code after 60 seconds. Check the internet connection, then try again.' }
    $code = (Get-Content $PairCode -Raw).Trim()
    Remove-Item $PairCode -Force
    if ($code -eq 'ALREADY_LINKED') {
        Write-Host 'WhatsApp is already linked on this PC: run install.ps1 -Status. If it stays disconnected, wait 5 minutes and run -Phone again (an unlinked session is cleared when the bridge restarts).'
        return
    }
    if ($code.StartsWith('ERROR')) { throw "WhatsApp refused the pairing request: $code" }
    Write-Host ''
    Write-Host "PAIRING CODE: $code"
    Write-Host 'On the phone: WhatsApp > Settings > Linked devices > Link a device > Link with phone number instead, then type this code within 2 minutes.'
    Write-Host 'Then run: install.ps1 -Status'
}

function Install-OrUpdate([switch]$OnlyIfNewer) {
    Assert-SmartAppControlOff
    Initialize-Data
    if ($ZipPath) {
        $tag = 'local-' + (Get-Date -Format 'yyyyMMddHHmmss')
        $url = $null
    } else {
        $release = Get-LatestRelease
        $tag = $release.Tag
        $url = $release.Url
    }
    $previous = Get-CurrentTarget
    $rejected = Join-Path $Data 'rejected-releases'
    if ($OnlyIfNewer) {
        if ((Get-ReleaseNumber $tag) -le (Get-ReleaseNumber (Get-CurrentTag))) { return }
        if ((Test-Path $rejected) -and ((Get-Content $rejected) -contains $tag)) { return }
    }

    $target = Install-Version $tag $url
    # The new server must at least import before Claude is pointed at it.
    $python = Join-Path $target 'server\.venv\Scripts\python.exe'
    Push-Location (Join-Path $target 'server')
    $saved = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $python -c 'import main' 2>&1 | Out-Null } finally { Pop-Location; $ErrorActionPreference = $saved }
    if ($LASTEXITCODE -ne 0) {
        Add-Content $rejected $tag
        throw "Release $tag fails to start its MCP server; kept the current version."
    }
    $wasConnected = [bool](Invoke-BridgeStatus).connected
    Stop-Bridge
    Set-Current $target
    Register-Tasks $target
    Start-Bridge

    if ($wasConnected) {
        if (-not (Wait-BridgeStatus 90).connected -and $previous) {
            Add-Content $rejected $tag
            Write-Step "Version $tag did not reconnect: going back to the previous version"
            Stop-Bridge
            Set-Current $previous
            Register-Tasks $previous
            Start-Bridge
            throw "Update to $tag failed; kept the previous version."
        }
    }
    $desktopChanged = Update-ClaudeDesktopConfig $target
    Update-ClaudeCode $target
    Remove-OldVersions
    Write-Step "WhatsApp MCP $tag is installed"
    if ($desktopChanged -and -not $OnlyIfNewer) {
        Write-Host 'Once WhatsApp is linked: quit Claude desktop completely (system tray icon > Quit) and reopen it to load the whatsapp tools.'
    }
}

function Uninstall-All {
    Stop-Bridge
    $active = Get-CurrentTarget
    if ($active -and (Test-VersionInUse $active)) {
        Start-Bridge
        throw 'Claude is still using the WhatsApp tools. Quit Claude desktop (system tray icon > Quit), then run this again.'
    }
    foreach ($task in @($BridgeTask, $UpdateTask)) {
        Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction SilentlyContinue
    }
    Update-ClaudeDesktopConfig $null -Remove | Out-Null
    Update-ClaudeCode $null -Remove
    Remove-Item $Versions -Recurse -Force -ErrorAction SilentlyContinue
    Remove-Item $ActiveFile, $RootScript -Force -ErrorAction SilentlyContinue
    Remove-Item (Join-Path $Root 'runtime') -Recurse -Force -ErrorAction SilentlyContinue
    if ($RemoveData) {
        Remove-Item $Root -Recurse -Force
        Write-Step 'Removed everything, including the WhatsApp session and messages. Also remove the device in WhatsApp > Linked devices.'
    } else {
        Write-Step "Removed. Session and messages kept in $Data (run with -Uninstall -RemoveData to delete them)."
    }
}

if ($Uninstall) { Uninstall-All; exit 0 }
if ($Status) { if (Show-Status) { exit 0 } else { exit 1 } }
if ($Update) {
    New-Item -ItemType Directory -Force -Path $Logs | Out-Null
    Start-Transcript -Path (Join-Path $Logs 'update.log') -Append | Out-Null
    try { Install-OrUpdate -OnlyIfNewer } finally { Stop-Transcript | Out-Null }
    exit 0
}
if ($Phone) {
    if (-not (Get-CurrentTarget)) { Install-OrUpdate }
    Request-PairingCode
    exit 0
}
Install-OrUpdate
if (-not (Wait-BridgeStatus 20).connected) {
    Write-Host ''
    Write-Host 'Next step: link WhatsApp with  install.ps1 -Phone <number with country code>'
}
