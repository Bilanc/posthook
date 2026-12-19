# posthook installer for Windows: downloads a prebuilt release and sets posthook up.
#
#   irm https://raw.githubusercontent.com/Bilanc/posthook/main/install.ps1 | iex
#
# It does what install.sh does on macOS and Linux, and runs in the Windows
# PowerShell every Windows 10 and 11 machine has (5.1) as well as PowerShell 7.
#
# What it does:
#   1. Download the posthook build for this machine from GitHub Releases
#      (sha256 verified) and install posthook.exe to %USERPROFILE%\.local\bin.
#   2. Add that folder to your user PATH if it is not on it yet.
#   3. Download the dashboard bundle into %USERPROFILE%\.posthook\dash
#      (best-effort; `posthook dash` needs Node >=24 at runtime).
#   4. If POSTHOOK_API_KEY is set: configure cloud sync.
#   5. Run `posthook init` (agent hooks and the git template).
#   6. If POSTHOOK_API_KEY is set: set up the engineer identity (work email),
#      then install the background sync service, which starts syncing at
#      once. It needs no administrator rights and registers nothing with
#      Windows: posthook starts `posthook sync --loop` hidden, and its hooks
#      start it again after a sign-in. Without a key, restart a service that
#      is already installed so the new build takes over.
#
# Environment variables it reads:
#   POSTHOOK_API_KEY          team ingest key: turns on cloud sync and the service
#   POSTHOOK_CLOUD_ENDPOINT   ingest base URL (default https://api.bilanc.co)
#   POSTHOOK_CLOUD_SYNC_MODE  full (default) or metadata_only. metadata_only
#                             keeps prompts, code and tool output on this machine.
#                             It can tighten a machine and never widens one:
#                             "full" leaves a machine that is already set to
#                             metadata_only as it is.
#   POSTHOOK_ENGINEER_EMAIL   work email to attribute sessions to (skips the prompt)
#   POSTHOOK_ENGINEER_NAME    display name to go with the email
#   POSTHOOK_VERSION          pin a release, e.g. 0.8.1 (default: latest)
#   POSTHOOK_INSTALL_DIR      where to put posthook.exe (default %USERPROFILE%\.local\bin)
#   POSTHOOK_NO_MODIFY_PATH   set to 1 to leave your user PATH alone
#   POSTHOOK_RELEASE_BASE_URL fetch the release files from here instead of
#                             GitHub (a mirror, or a test). An https://
#                             address, or http:// on this machine only.
#
# When it ends, $LASTEXITCODE is 0 if posthook was installed and 1 if not. It
# never calls `exit`, which would close the window it was pasted into. To get
# an exit code out of an unattended run:
#   powershell -NoProfile -Command "irm <url> | iex; exit $LASTEXITCODE"
#
# Rules for editing this file. It is read as text and run with iex, and the
# team install link puts lines that set the variables above in front of it:
#   - no param() block and no #Requires line;
#   - no `exit`;
#   - ASCII only, since Windows PowerShell does not assume UTF-8;
#   - only cmdlets that are compiled into PowerShell, and .NET for the rest.
#     Get-FileHash and Expand-Archive are scripts, and the execution policy a
#     new Windows machine starts with (Restricted) does not load scripts.

& {
    $ErrorActionPreference = 'Stop'
    # Windows PowerShell redraws a progress bar for every block it downloads,
    # which makes a download many times slower.
    $ProgressPreference = 'SilentlyContinue'

    $repo = 'Bilanc/posthook'
    $defaultEndpoint = 'https://api.bilanc.co'
    $tmp = $null

    function Write-Info([string]$Text) { Write-Host $Text }
    function Write-Warn([string]$Text) { Write-Host $Text -ForegroundColor Yellow }

    # Runs a program: posthook, or tar. Its exit code is in $LASTEXITCODE
    # afterwards. posthook reports progress on stderr, and with 'Stop' in
    # force Windows PowerShell can turn a line on stderr into an error that
    # ends the script, so the preference is relaxed for the length of the call.
    function Invoke-Program {
        param([string]$Exe, [string[]]$Arguments)
        $ErrorActionPreference = 'Continue'
        & $Exe @Arguments
    }

    # The same, with nothing shown, for a call whose failure is expected and
    # does not matter.
    function Invoke-ProgramQuietly {
        param([string]$Exe, [string[]]$Arguments)
        $ErrorActionPreference = 'Continue'
        try { & $Exe @Arguments *> $null } catch { }
    }

    function Save-Url {
        param([string]$Url, [string]$Path)
        Invoke-WebRequest -Uri $Url -OutFile $Path -UseBasicParsing
    }

    # True when a download failed because the server has no such file.
    function Test-NotFound($ErrorRecord) {
        $response = $ErrorRecord.Exception.Response
        return ($null -ne $response) -and ([int]$response.StatusCode -eq 404)
    }

    function Get-Sha256 {
        param([string]$Path)
        $sha = [System.Security.Cryptography.SHA256]::Create()
        $stream = [System.IO.File]::OpenRead($Path)
        try {
            return ([System.BitConverter]::ToString($sha.ComputeHash($stream)) -replace '-', '').ToLowerInvariant()
        } finally {
            $stream.Dispose()
            $sha.Dispose()
        }
    }

    # Stops unless File has the sha256 that the checksums file lists for it.
    function Assert-Checksum {
        param([string]$File, [string]$Checksums)
        $name = [System.IO.Path]::GetFileName($File)
        $expected = $null
        foreach ($line in [System.IO.File]::ReadAllLines($Checksums)) {
            $parts = $line.Trim() -split '\s+'
            if ($parts.Count -eq 2 -and $parts[1] -eq $name) { $expected = $parts[0].ToLowerInvariant() }
        }
        if (-not $expected) { throw "no checksum listed for $name" }
        $actual = Get-Sha256 $File
        if ($expected -ne $actual) { throw "checksum mismatch for $name (expected $expected, got $actual)" }
    }

    # amd64 or arm64, by the machine and not by the PowerShell that happens to
    # be running: a 32-bit PowerShell on 64-bit Windows still gets a 64-bit build.
    function Get-Arch {
        $arch = $null
        try { $arch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() } catch { }
        if (-not $arch) { $arch = $env:PROCESSOR_ARCHITEW6432 }
        if (-not $arch) { $arch = $env:PROCESSOR_ARCHITECTURE }
        switch ("$arch".ToUpperInvariant()) {
            'X64' { return 'amd64' }
            'AMD64' { return 'amd64' }
            'ARM64' { return 'arm64' }
        }
        throw "unsupported architecture: $arch (posthook is built for 64-bit Windows on x64 and ARM64)"
    }

    # Deletes a folder and everything in it. A read-only file stops .NET from
    # deleting the folder it is in, and tar marks a file read-only when the
    # archive says nobody may write to it, so that mark is cleared first.
    function Remove-Directory {
        param([string]$Path)
        if (-not (Test-Path -LiteralPath $Path)) { return }
        foreach ($file in [System.IO.Directory]::GetFiles($Path, '*', [System.IO.SearchOption]::AllDirectories)) {
            [System.IO.File]::SetAttributes($file, [System.IO.FileAttributes]::Normal)
        }
        try {
            [System.IO.Directory]::Delete($Path, $true)
        } catch {
            # A virus scanner or the search indexer can hold a file for a moment.
            Start-Sleep -Milliseconds 500
            [System.IO.Directory]::Delete($Path, $true)
        }
    }

    # A folder as it is compared with the entries of PATH: variables filled
    # in, no trailing backslash.
    function Get-ComparableDir {
        param([string]$Dir)
        return [Environment]::ExpandEnvironmentVariables($Dir).Trim().Replace('/', '\').TrimEnd('\')
    }

    # Adds Dir to the end of the user's own PATH, the one Windows keeps in the
    # registry and gives to every program the user starts. Returns $true when
    # it was added and $false when it was already there. The value is read
    # and written as it is stored, so entries such as %USERPROFILE%\bin keep
    # their variable, and nothing already on PATH is changed or reordered.
    function Add-UserPath {
        param([string]$Dir)
        $want = Get-ComparableDir $Dir
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        if ($null -eq $key) { throw 'cannot open the user environment in the registry' }
        try {
            $current = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            foreach ($entry in $current.Split(';')) {
                if ($entry.Trim() -ne '' -and (Get-ComparableDir $entry) -eq $want) { return $false }
            }
            $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
            if ($current -ne '') { $kind = $key.GetValueKind('Path') }
            if ($current -eq '') { $new = $Dir }
            elseif ($current.EndsWith(';')) { $new = $current + $Dir }
            else { $new = $current + ';' + $Dir }
            $key.SetValue('Path', $new, $kind)
        } finally {
            $key.Close()
        }
        # Programs that are already running, the Start menu and Explorer among
        # them, learn of the change from a broadcast, and setting a user
        # variable sends one. A variable is set and removed again for that.
        $signal = 'POSTHOOK_PATH_CHANGED_' + [Guid]::NewGuid().ToString('N')
        [Environment]::SetEnvironmentVariable($signal, '1', 'User')
        [Environment]::SetEnvironmentVariable($signal, $null, 'User')
        return $true
    }

    # Puts the new posthook.exe in place. Windows does not let a program that
    # is running be overwritten or deleted, and posthook may be running right
    # now: a hook that has just fired, the sync loop, or `posthook update`,
    # which is what started this script. A running program can be renamed,
    # though. So the old file is moved aside, the new one takes its name, and
    # the old one is deleted now if nothing is using it and by a later run
    # if something is.
    function Install-Binary {
        param([string]$Source, [string]$Dir)
        New-Item -ItemType Directory -Force -Path $Dir | Out-Null
        $target = Join-Path $Dir 'posthook.exe'
        foreach ($stale in @(Get-ChildItem -LiteralPath $Dir -Filter 'posthook.exe.posthook-old-*' -ErrorAction SilentlyContinue)) {
            # Only what posthook moved aside itself: its own name in the
            # mark, then eight hex digits from this script or the process id
            # that `posthook uninstall` uses. A copy somebody made by hand,
            # posthook.exe.old-20261218 say, does not have the mark and is
            # theirs.
            if ($stale.PSIsContainer -or $stale.Name -notmatch '^posthook\.exe\.posthook-old-([0-9a-f]{8}|[0-9]+)$') { continue }
            try { Remove-Item -LiteralPath $stale.FullName -Force } catch { }
        }
        $aside = $null
        if (Test-Path -LiteralPath $target) {
            $aside = $target + '.posthook-old-' + [Guid]::NewGuid().ToString('N').Substring(0, 8)
            Move-Item -LiteralPath $target -Destination $aside -Force
        }
        try {
            Copy-Item -LiteralPath $Source -Destination $target -Force
        } catch {
            if ($aside) { Move-Item -LiteralPath $aside -Destination $target -Force }
            throw
        }
        if ($aside) {
            try { Remove-Item -LiteralPath $aside -Force } catch { }
        }
        return $target
    }

    # Replaces the dashboard bundle. Never fatal: posthook works without it.
    function Install-Dashboard {
        param([string]$Url, [string]$Bin, [string]$DataDir, [string]$Version)
        $archive = Join-Path $tmp 'dash.tar.gz'
        try {
            Save-Url $Url $archive
        } catch {
            Write-Warn "Dashboard bundle not found for $Version - skipping. The CLI is fully functional; ``posthook dash`` won't be available."
            return
        }
        # The tar that ships with Windows 10 (1803) and later. Asked for by its
        # full path: the tar that Git for Windows puts on PATH reads C:\... as
        # the name of another computer.
        $tar = Join-Path $env:SystemRoot 'System32\tar.exe'
        if (-not (Test-Path -LiteralPath $tar)) {
            $found = Get-Command tar.exe -ErrorAction SilentlyContinue
            if ($found) { $tar = $found.Source } else { $tar = $null }
        }
        if (-not $tar) {
            Write-Warn 'No tar.exe on this machine (it comes with Windows 10 1803 and later) - skipping the dashboard bundle.'
            return
        }
        $dashDir = Join-Path $DataDir 'dash'
        # A dashboard that is running has this folder as its working directory,
        # and Windows will not delete a folder a program is working in.
        if (Test-Path -LiteralPath (Join-Path $DataDir 'dash.pid')) {
            Invoke-Program $Bin @('dash', '--stop')
        }
        try {
            Remove-Directory $dashDir
            New-Item -ItemType Directory -Force -Path $dashDir | Out-Null
        } catch {
            Write-Warn "Could not replace the dashboard bundle in $dashDir (is the dashboard running? stop it with: posthook dash --stop). Keeping the old one."
            return
        }
        Invoke-Program $tar @('-xzf', $archive, '-C', $dashDir)
        if ($LASTEXITCODE -ne 0) {
            Write-Warn "Could not unpack the dashboard bundle (tar exited with $LASTEXITCODE). ``posthook dash`` won't be available."
            return
        }
        Write-Info "Installed dashboard bundle -> $dashDir (run it with: posthook dash; needs Node >=24)"
    }

    try {
        # -----------------------------------------------------------------
        # Checks
        # -----------------------------------------------------------------
        if ($env:OS -ne 'Windows_NT') {
            throw 'this installer is for Windows. On macOS and Linux use install.sh.'
        }
        if ($ExecutionContext.SessionState.LanguageMode -ne 'FullLanguage') {
            throw "this PowerShell runs in $($ExecutionContext.SessionState.LanguageMode) mode, which your organisation has set and which this installer cannot work in. Download the zip for Windows from https://github.com/$repo/releases instead."
        }
        # Go asks Windows for the home folder through USERPROFILE, so that is
        # where posthook keeps its data. $HOME can be somewhere else (a network
        # drive, on some company machines).
        $userHome = $env:USERPROFILE
        if (-not $userHome) { throw 'USERPROFILE is not set, so there is no home folder to install into' }
        # Windows PowerShell on an older Windows 10 does not offer TLS 1.2 by
        # itself, and GitHub accepts nothing older.
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

        $installDir = $env:POSTHOOK_INSTALL_DIR
        if (-not $installDir) { $installDir = Join-Path $userHome '.local\bin' }
        $dataDir = Join-Path $userHome '.posthook'
        $apiKey = $env:POSTHOOK_API_KEY
        # The sync mode this run sets, if any. The installer never widens a
        # machine: "full" is not written, for the reason install.sh gives.
        # `posthook update` runs this script with the environment of the
        # terminal it is typed in, and one that still has the team install's
        # variables set would otherwise switch a machine that was set to
        # metadata_only back to sending prompts and code. Widening is done on
        # purpose, on the machine: posthook sync --set-sync-mode full.
        # Read the way posthook reads it: spaces and capitals forgiven.
        $syncMode = $env:POSTHOOK_CLOUD_SYNC_MODE
        $syncModeKept = $false
        if ($syncMode -and ($syncMode.Trim().ToLowerInvariant() -eq 'full')) {
            $syncMode = $null
            $syncModeKept = $true
        }
        # Only spaces is not set at all. posthook would read it as its
        # default, full, and write that.
        if ($syncMode -and ($syncMode.Trim() -eq '')) { $syncMode = $null }
        $endpoint = $env:POSTHOOK_CLOUD_ENDPOINT
        if (-not $endpoint) { $endpoint = $defaultEndpoint }

        # -----------------------------------------------------------------
        # Resolve platform + version
        # -----------------------------------------------------------------
        $arch = Get-Arch
        $ver = $env:POSTHOOK_VERSION
        if (-not $ver) {
            Write-Info 'Resolving latest posthook release...'
            try {
                $ver = (Invoke-RestMethod -Uri "https://api.github.com/repos/$repo/releases/latest" -UseBasicParsing).tag_name
            } catch {
                $ver = $null
            }
            if (-not $ver) { throw 'could not resolve the latest release (set POSTHOOK_VERSION to install a specific one)' }
        }
        $ver = $ver -replace '^v', '' # archives are named without the leading v
        $base = $env:POSTHOOK_RELEASE_BASE_URL
        if ($base) {
            $base = $base.TrimEnd('/')
            # checksums.txt comes from the same place as the archive, so it
            # proves something only over a connection that nobody on the way
            # can change. Plain http is for a server on this machine, which
            # is how the tests serve a release.
            if ($base -notmatch '^https://' -and $base -notmatch '^http://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?(/|$)') {
                throw "POSTHOOK_RELEASE_BASE_URL must be an https:// address (it is $base). Over plain http the download and its checksum could both be replaced on the way."
            }
        } else {
            $base = "https://github.com/$repo/releases/download/v$ver"
        }
        $asset = "posthook_${ver}_windows_${arch}.zip"

        # -----------------------------------------------------------------
        # 1. Download + verify + install the binary
        # -----------------------------------------------------------------
        $tmp = Join-Path ([System.IO.Path]::GetTempPath()) ('posthook-install-' + [Guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Force -Path $tmp | Out-Null

        Write-Info "Downloading posthook $ver (windows/$arch)..."
        $zip = Join-Path $tmp $asset
        try {
            Save-Url "$base/$asset" $zip
        } catch {
            if (Test-NotFound $_) {
                throw "posthook $ver has no build for Windows ($asset is not among its release files). Windows builds start with 0.8.1."
            }
            throw "could not download $base/$asset : $($_.Exception.Message)"
        }
        $sums = Join-Path $tmp 'checksums.txt'
        try {
            Save-Url "$base/checksums.txt" $sums
        } catch {
            throw "could not download $base/checksums.txt : $($_.Exception.Message)"
        }
        Assert-Checksum $zip $sums

        $unpacked = Join-Path $tmp 'unpacked'
        Add-Type -AssemblyName System.IO.Compression.FileSystem
        [System.IO.Compression.ZipFile]::ExtractToDirectory($zip, $unpacked)
        $newBin = Join-Path $unpacked 'posthook.exe'
        if (-not (Test-Path -LiteralPath $newBin)) { throw 'release archive did not contain posthook.exe' }

        # A team policy of metadata-only is written BEFORE the binary swap,
        # using the freshly downloaded binary, for the reason install.sh gives:
        # a sync service from an earlier install picks the new binary up as
        # soon as it lands and reads config.json as it is at that moment. It
        # also means a release that predates --set-sync-mode fails before
        # anything on the machine has changed.
        if ($apiKey -and $syncMode) {
            Write-Info "Configuring cloud sync -> $endpoint (sync mode: $syncMode)"
            Invoke-Program $newBin @('sync', '--set-endpoint', $endpoint, '--set-token', $apiKey, '--set-enabled', 'true', '--set-sync-mode', $syncMode)
            if ($LASTEXITCODE -ne 0) {
                throw "posthook $ver does not support --set-sync-mode $syncMode. Nothing was installed or changed. Install a newer release (unset POSTHOOK_VERSION) or ask your admin."
            }
        }

        $bin = Install-Binary $newBin $installDir
        Write-Info "Installed posthook -> $bin"

        # -----------------------------------------------------------------
        # 2. PATH
        # -----------------------------------------------------------------
        $onPath = $false
        foreach ($entry in "$env:Path".Split(';')) {
            if ($entry.Trim() -ne '' -and (Get-ComparableDir $entry) -eq (Get-ComparableDir $installDir)) { $onPath = $true }
        }
        $pathNote = $null
        if ($onPath) {
            # Already found from here: another tool put the folder on PATH, or
            # an earlier install did.
        } elseif ($env:POSTHOOK_NO_MODIFY_PATH -eq '1') {
            $pathNote = "NOTE: $installDir is not on your PATH (POSTHOOK_NO_MODIFY_PATH is set). Add it to run posthook by name."
        } else {
            try {
                if (Add-UserPath $installDir) {
                    $pathNote = "Added $installDir to your user PATH. Terminals that are already open need restarting to see it; this one has it now."
                }
                # This window, so that `posthook` works as soon as the script ends.
                $env:Path = "$env:Path".TrimEnd(';') + ';' + $installDir
            } catch {
                $pathNote = "NOTE: could not add $installDir to your user PATH ($($_.Exception.Message)). Add it yourself to run posthook by name."
            }
        }

        # -----------------------------------------------------------------
        # 3. Download the dashboard bundle (best-effort; needs Node >=24 at runtime)
        # -----------------------------------------------------------------
        Install-Dashboard "$base/posthook-dash.tar.gz" $bin $dataDir $ver

        # -----------------------------------------------------------------
        # 4. Configure cloud sync (only with a team key)
        # -----------------------------------------------------------------
        # (With a sync mode to set this already happened in step 1, before
        # the binary swap.)
        if ($apiKey -and -not $syncMode) {
            Write-Info ''
            Write-Info "Configuring cloud sync -> $endpoint"
            Invoke-Program $bin @('sync', '--set-endpoint', $endpoint, '--set-token', $apiKey, '--set-enabled', 'true')
            if ($LASTEXITCODE -ne 0) { throw 'could not write the cloud sync settings' }
            if ($syncModeKept) {
                Write-Info 'Sync mode: left as it is on this machine (full, unless it was set to metadata_only).'
                Write-Info '  To widen it on purpose: posthook sync --set-sync-mode full'
            }
        }

        # -----------------------------------------------------------------
        # 5. Wire up hooks + the git template
        # -----------------------------------------------------------------
        Write-Info ''
        Write-Info 'Setting up agent hooks...'
        Invoke-Program $bin @('init')
        if ($LASTEXITCODE -ne 0) { throw '`posthook init` failed' }

        # -----------------------------------------------------------------
        # 6. Engineer identity and the background sync service (only with a team key)
        # -----------------------------------------------------------------
        if ($apiKey) {
            # The prompt reads the console directly inside posthook, so it works
            # however this script was started. Never fatal.
            Write-Info ''
            Write-Info 'Setting up engineer identity (attributes your sessions on the team dashboard)...'
            Invoke-Program $bin @('identity', '--setup')
            if ($LASTEXITCODE -ne 0) { Write-Warn 'Identity not set. Finish later with: posthook identity --setup' }

            Write-Info ''
            Write-Info 'Installing the background sync service...'
            Invoke-Program $bin @('service', 'install')
            if ($LASTEXITCODE -ne 0) {
                Write-Warn 'Could not install the background sync service. Sync is configured; try again with: posthook service install'
            }
        } else {
            # A reinstall without a key upgrades the binary, but a service from
            # an earlier team install keeps running the old one until it is
            # restarted. Does nothing when no service is installed.
            Invoke-ProgramQuietly $bin @('service', 'restart')
        }

        Write-Info ''
        if ($pathNote) { Write-Warn $pathNote }
        Write-Info 'Done. Verify with: posthook status'
        $global:LASTEXITCODE = 0
    } catch {
        Write-Host "error: $($_.Exception.Message)" -ForegroundColor Red
        $global:LASTEXITCODE = 1
    } finally {
        if ($tmp) {
            try { Remove-Directory $tmp } catch { }
        }
    }
}
