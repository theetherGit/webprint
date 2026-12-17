# Installs the Webprint desktop helper on Windows, so the print server shows up
# as a normal printer in every app. In PowerShell, as your normal user:
#
#   irm https://raw.githubusercontent.com/theetherGit/webprint/main/install.ps1 | iex
#
# With the server address filled in, so setup only asks for the password:
#   & ([scriptblock]::Create((irm https://raw.githubusercontent.com/theetherGit/webprint/main/install.ps1))) -Server https://print.example.com
#
# To take it off again, the same line with -Uninstall instead of -Server.
# Once installed, "webprint-helper update" and "webprint-helper remove" do the
# same as running this again and as -Uninstall.
#
# What it does: downloads the helper from the project's newest GitHub release,
# checks it against the release's checksum list, puts it in
# %LOCALAPPDATA%\Programs\webprint-helper, and runs "webprint-helper setup".
#
# Settings (environment variables), all optional, as in install.sh:
#   WEBPRINT_VERSION, WEBPRINT_INSTALL_DIR, WEBPRINT_REPO,
#   WEBPRINT_DOWNLOAD_BASE, WEBPRINT_PASSWORD
#
# Written for Windows PowerShell 5.1 (what Windows ships) and newer. It never
# calls "exit", which would close the window it was pasted into.
param([string]$Server, [switch]$Uninstall)

function Install-WebprintHelper([string]$Server, [switch]$Uninstall) {
  $ErrorActionPreference = 'Stop'
  $ProgressPreference = 'SilentlyContinue' # the progress bar makes 5.1 downloads very slow

  if ($env:OS -ne 'Windows_NT') { throw 'Not installed: this installer is for Windows. On macOS and Linux use install.sh.' }
  if (-not [Environment]::Is64BitOperatingSystem) { throw 'Not installed: there is no build for 32-bit Windows.' }

  $repo = if ($env:WEBPRINT_REPO) { $env:WEBPRINT_REPO } else { 'theetherGit/webprint' }
  $dir = if ($env:WEBPRINT_INSTALL_DIR) { $env:WEBPRINT_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\webprint-helper' }
  $exe = Join-Path $dir 'webprint-helper.exe'
  # 64-bit ARM Windows 11 runs this build too
  $asset = 'webprint-helper-windows-amd64.exe'

  # Runs the helper on this console directly. Through PowerShell's own pipeline
  # its questions could stay hidden until they were answered.
  function Invoke-Helper([string]$Arguments) {
    $info = New-Object System.Diagnostics.ProcessStartInfo $exe, $Arguments
    $info.UseShellExecute = $false
    $process = [System.Diagnostics.Process]::Start($info)
    $process.WaitForExit()
    $process.ExitCode
  }

  # Windows does not let a running program be replaced or deleted.
  function Stop-Helper {
    $running = @(Get-Process -Name 'webprint-helper' -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe })
    foreach ($process in $running) {
      Stop-Process -InputObject $process -Force
      $process.WaitForExit()
    }
  }

  if ($Uninstall) {
    if (-not (Test-Path -LiteralPath $exe)) { Write-Host "Nothing to remove: $exe is not there."; return }
    Stop-Helper
    if ((Invoke-Helper 'remove') -ne 0) { Write-Host 'The helper reported a problem while removing its printers. Check Settings > Printers.' }
    if (Test-Path -LiteralPath $exe) { Remove-Item -LiteralPath $exe -Force } # older versions leave it behind
    Write-Host "Removed $exe."
    return
  }

  $from = if ($env:WEBPRINT_DOWNLOAD_BASE) { $env:WEBPRINT_DOWNLOAD_BASE }
  elseif ($env:WEBPRINT_VERSION) { "https://github.com/$repo/releases/download/$($env:WEBPRINT_VERSION)" }
  else { "https://github.com/$repo/releases/latest/download" }

  # Download next to where it goes, and check it before touching what is there.
  New-Item -ItemType Directory -Force -Path $dir | Out-Null
  $new = Join-Path $dir 'download.tmp'
  $list = Join-Path $dir 'checksums.tmp'
  try {
    Write-Host "Downloading $asset ..."
    Invoke-WebRequest -UseBasicParsing -Uri "$from/$asset" -OutFile $new
    Invoke-WebRequest -UseBasicParsing -Uri "$from/checksums.txt" -OutFile $list
    $want = Get-Content -LiteralPath $list | ForEach-Object {
      $hash, $name = $_ -split '\s+\*?', 2
      if ($name -eq $asset) { $hash }
    }
    if (-not $want) { throw "Not installed: the checksum list has no entry for $asset." }
    if ((Get-FileHash -LiteralPath $new -Algorithm SHA256).Hash -ne $want) {
      throw 'Not installed: the download does not match its checksum. Try again.'
    }
    Stop-Helper
    Move-Item -LiteralPath $new -Destination $exe -Force
  } finally {
    Remove-Item -LiteralPath $new, $list -Force -ErrorAction SilentlyContinue
  }
  Write-Host "Installed $(& $exe version) at $exe"

  # Set up, or carry on with the settings that are already there.
  $settings = if ($env:WEBPRINT_HELPER_DIR) { $env:WEBPRINT_HELPER_DIR } else { Join-Path $env:APPDATA 'webprint-helper' }
  if ((Test-Path -LiteralPath (Join-Path $settings 'config.json')) -and -not $Server) {
    Write-Host 'Found existing settings, keeping them.'
    $code = Invoke-Helper 'restart'
  } elseif ($Server) {
    $code = Invoke-Helper "setup -server `"$Server`""
  } else {
    $code = Invoke-Helper 'setup'
  }
  if ($code -ne 0) { Write-Host "Setup did not finish. To try again, run:  & '$exe' setup" }
  else { Write-Host "To check on it later, run:  & '$exe' status" }
}

Install-WebprintHelper -Server $Server -Uninstall:$Uninstall
