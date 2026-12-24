# Start Claude on the server, working in the current folder of this PC.
param([switch]$Check)
$c = Get-Content "$PSScriptRoot\config.json" -Raw -Encoding UTF8 | ConvertFrom-Json
$dir = (Get-Location).ProviderPath.TrimEnd('\')
if ("$dir\" -notlike ([WildcardPattern]::Escape($c.Root) + '\*')) {
  Write-Host "Claude can only be used inside $($c.Root). Current folder: $dir"; exit 1
}
if ($dir -ne $c.Root) {
  # A folder moved in from elsewhere keeps its old permissions; new ones inherit.
  $proj = Join-Path $c.Root ($dir.Substring($c.Root.Length + 1).Split('\')[0])
  if (-not ((Get-Acl -LiteralPath $proj).Access | Where-Object { $_.IdentityReference.Value -like '*\claudedev' })) {
    Write-Host "Granting Claude access to $proj ..."
    icacls $proj /grant 'claudedev:(OI)(CI)M' /C /Q
  }
}
if ($Check) { "ok: $dir"; exit 0 }
$b64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($dir.Replace('\', '/')))
$o = @('-t', '-p', "$($c.Port)", '-o', 'ServerAliveInterval=15')
if ($c.IdentityFile) { $o += @('-i', $c.IdentityFile) }
# The old console draws line symbols two cells wide unless it is set to UTF-8.
try { [Console]::InputEncoding = [Console]::OutputEncoding = New-Object Text.UTF8Encoding $false } catch { }
if (-not $env:WT_SESSION) { Write-Host 'Tip: if the screen looks broken, run rclaude inside Windows Terminal.' }
ssh @o $c.Server "~/.local/bin/rclaude-start --target windows $b64"
exit $LASTEXITCODE
