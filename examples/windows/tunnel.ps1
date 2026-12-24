# Keeps a reverse tunnel open: server 127.0.0.1:<TunnelPort> -> this PC's sshd.
$c = Get-Content "$PSScriptRoot\config.json" -Raw -Encoding UTF8 | ConvertFrom-Json
$o = @('-p', "$($c.Port)", '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15', '-o', 'ServerAliveInterval=15', '-o', 'ServerAliveCountMax=3')
if ($c.IdentityFile) { $o += @('-i', $c.IdentityFile) }
while ($true) {
  # After sleep the server may still hold the port for the old, dead connection.
  ssh @o $c.Server "~/.local/bin/rclaude-free-port $($c.TunnelPort)" 2>&1 | Out-Null
  if ($LASTEXITCODE -eq 0) {
    ssh -N @o -o ExitOnForwardFailure=yes -R "127.0.0.1:$($c.TunnelPort):127.0.0.1:22" $c.Server 2>&1 |
      ForEach-Object { "$(Get-Date -Format s) $_" } | Set-Content "$PSScriptRoot\tunnel.log"
  }
  Start-Sleep 15
}
