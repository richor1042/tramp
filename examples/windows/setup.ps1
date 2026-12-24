<#
Prepares this Windows PC so that Claude Code on a server can work on it as the
restricted user "claudedev". Run in an elevated PowerShell. Safe to run again.
#>
param(
  [Parameter(Mandatory)][string]$Root,        # folder that holds your projects
  [Parameter(Mandatory)][string]$PublicKey,   # the server's public key
  [string]$Server,                            # user@host
  [int]$Port = 22,
  [string]$IdentityFile,                      # your key for the server; empty = ssh default
  [int]$TunnelPort = 2223,
  [string]$Owner = "$env:USERDOMAIN\$env:USERNAME",
  [switch]$SkipTunnel
)
$ErrorActionPreference = 'Stop'
$user = 'claudedev'
$mark = 'Restricted account for Claude (tramp)'
function Step($t) { Write-Host "== $t" -ForegroundColor Cyan }
function Native($what) { if ($LASTEXITCODE -ne 0) { throw "$what failed (exit code $LASTEXITCODE)" } }

$me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Please run this in PowerShell opened with "Run as administrator".' }
if ($PublicKey -notmatch '^ssh-ed25519 [A-Za-z0-9+/=]+( [\w.@-]+)?$') { throw 'PublicKey is not an ssh-ed25519 public key.' }
if (-not $SkipTunnel -and -not $Server) { throw 'Server is required (user@host).' }
$Root = (Resolve-Path -LiteralPath $Root).ProviderPath.TrimEnd('\')
$blocked = @($env:SystemDrive, $env:SystemRoot, $env:ProgramFiles, $env:USERPROFILE, (Split-Path $env:USERPROFILE))
if ($Root -match '^[A-Za-z]:$' -or $blocked -contains $Root) { throw "Choose a projects folder, not $Root itself." }

Step 'PowerShell 7'
$pwsh = "$env:ProgramFiles\PowerShell\7\pwsh.exe"
if (-not (Test-Path $pwsh)) {
  if (Get-Command winget -ErrorAction SilentlyContinue) {
    winget install --id Microsoft.PowerShell --exact --source winget --scope machine --accept-package-agreements --accept-source-agreements
  }
  if (-not (Test-Path $pwsh)) { throw 'Install PowerShell 7 (the MSI) from https://aka.ms/powershell, then run this again.' }
}

Step "User $user"
# The password is random and not kept: the account is only used with the key.
$bytes = New-Object byte[] 24
[Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
$pw = ConvertTo-SecureString ('aA1!' + [Convert]::ToBase64String($bytes)) -AsPlainText -Force
$acct = Get-LocalUser -Name $user -ErrorAction SilentlyContinue
if ($acct -and $acct.Description -ne $mark) { throw "A user named $user already exists and was not made by this script. Remove or rename it first." }
if ($acct) { Set-LocalUser -Name $user -Password $pw }
else { New-LocalUser -Name $user -Password $pw -PasswordNeverExpires -Description $mark | Out-Null }
$sid = (Get-LocalUser -Name $user).SID.Value
if (-not (Get-LocalGroupMember -SID S-1-5-32-545 -ErrorAction SilentlyContinue | Where-Object { $_.SID.Value -eq $sid })) {
  Add-LocalGroupMember -SID S-1-5-32-545 -Member $user
}

Step 'Key'
# Starting anything as the new user makes Windows create its profile folder.
$cred = New-Object Management.Automation.PSCredential("$env:COMPUTERNAME\$user", $pw)
$p = Start-Process "$env:SystemRoot\System32\whoami.exe" -Credential $cred -LoadUserProfile -WorkingDirectory $env:SystemRoot -PassThru -WindowStyle Hidden
if (-not $p.WaitForExit(60000)) { throw 'Creating the user profile timed out.' }
$prof = (Get-CimInstance Win32_UserProfile -Filter "SID='$sid'").LocalPath
if (-not $prof -or -not (Test-Path $prof)) { throw 'The user profile was not created.' }
New-Item -ItemType Directory -Force "$prof\.ssh" | Out-Null
Set-Content -LiteralPath "$prof\.ssh\authorized_keys" -Encoding ascii -Value (
  'restrict,port-forwarding,permitopen="localhost:*",permitopen="127.0.0.1:*",from="127.0.0.1,::1" ' + $PublicKey)

Step 'SSH service'
$hadSshd = [bool](Get-Service sshd -ErrorAction SilentlyContinue)
if (-not $hadSshd) { Add-WindowsCapability -Online -Name OpenSSH.Server~~~~0.0.1.0 | Out-Null }
if (-not (Test-Path HKLM:\SOFTWARE\OpenSSH)) { New-Item HKLM:\SOFTWARE\OpenSSH | Out-Null }
$old = (Get-ItemProperty HKLM:\SOFTWARE\OpenSSH).DefaultShell
if ($old -and $old -ne $pwsh) { Write-Warning "SSH default shell changed from $old to $pwsh (applies to all SSH users)." }
New-ItemProperty -Path HKLM:\SOFTWARE\OpenSSH -Name DefaultShell -PropertyType String -Force -Value $pwsh | Out-Null
# Newer Windows versions only let administrators and this group log in.
$grp = Get-LocalGroup | Where-Object { $_.SID.Value -eq 'S-1-5-32-585' -or $_.Name -eq 'OpenSSH Users' } | Select-Object -First 1
if ($grp -and -not (Get-LocalGroupMember -Group $grp -ErrorAction SilentlyContinue | Where-Object { $_.SID.Value -eq $sid })) {
  Add-LocalGroupMember -Group $grp -Member $user
}
Set-Service sshd -StartupType Automatic
Start-Service sshd   # writes the default configuration and host keys
if ($hadSshd) {
  Write-Warning 'The SSH service was already installed, so sshd_config was left as it is.'
} else {
  $conf = "$env:ProgramData\ssh\sshd_config"
  $new = @('# Claude tunnel: this PC only, keys only', 'ListenAddress 127.0.0.1', 'PasswordAuthentication no') + @(Get-Content $conf)
  Set-Content -LiteralPath $conf -Encoding ascii -Value $new
  Restart-Service sshd
}

Step "Access to $Root"
icacls $Root /grant "${user}:(OI)(CI)M" "${Owner}:(OI)(CI)M" /C /Q; Native 'icacls'
foreach ($d in Get-PSDrive -PSProvider FileSystem | Where-Object { $_.Root -match '^[A-Z]:\\$' -and $_.Root -ne "$env:SystemDrive\" }) {
  $open = (Get-Acl $d.Root -ErrorAction SilentlyContinue).Access | Where-Object {
    $_.AccessControlType -eq 'Allow' -and $_.IdentityReference.Translate([Security.Principal.SecurityIdentifier]).Value -in 'S-1-1-0', 'S-1-5-11', 'S-1-5-32-545' }
  if ($open) { Write-Warning "$($d.Root) is open to all users of this PC, so Claude can reach it too." }
}

if ($SkipTunnel) { Step 'Done (tunnel skipped)'; return }

Step 'Tunnel and rclaude'
$ssh = @('-p', "$Port", '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=20')
if ($IdentityFile) { $IdentityFile = (Resolve-Path -LiteralPath $IdentityFile).ProviderPath; $ssh += @('-i', $IdentityFile) }
Get-Content "$env:ProgramData\ssh\ssh_host_ed25519_key.pub" | ssh @ssh $Server "~/.local/bin/rclaude-register windows $TunnelPort"
Native 'Logging in to the server with your key'
$home2 = "$env:LOCALAPPDATA\claude-tunnel"
New-Item -ItemType Directory -Force "$home2\bin" | Out-Null
foreach ($f in 'tunnel.ps1', 'rclaude.ps1') { Copy-Item "$PSScriptRoot\$f" $home2 -Force }
Set-Content "$home2\bin\rclaude.cmd" -Encoding ascii -Value '@powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0..\rclaude.ps1" %*'
@{ Root = $Root; Server = $Server; Port = $Port; IdentityFile = $IdentityFile; TunnelPort = $TunnelPort } | ConvertTo-Json | Set-Content "$home2\config.json" -Encoding UTF8
$path = [Environment]::GetEnvironmentVariable('Path', 'User')
if (($path -split ';') -notcontains "$home2\bin") { [Environment]::SetEnvironmentVariable('Path', ("$path;$home2\bin").TrimStart(';'), 'User') }
$act = New-ScheduledTaskAction -Execute "$env:SystemRoot\System32\WindowsPowerShell\v1.0\powershell.exe" `
  -Argument "-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$home2\tunnel.ps1`""
$set = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew
Stop-ScheduledTask -TaskName claude-tunnel -ErrorAction SilentlyContinue
Register-ScheduledTask -TaskName claude-tunnel -Force -Action $act -Settings $set -Trigger (New-ScheduledTaskTrigger -AtLogOn -User $Owner) `
  -Principal (New-ScheduledTaskPrincipal -UserId $Owner -LogonType Interactive -RunLevel Limited) | Out-Null
Start-ScheduledTask -TaskName claude-tunnel
Step 'Done. Open a new terminal, go to a project and run: rclaude'
