# tests/install/run.ps1 -- install.ps1 test suite against LOCAL fixtures.
#
# No network and no real releases are involved: this script builds fake
# release archives + checksums.txt in a temp directory, serves them on
# 127.0.0.1 with tests/install/fixture_server.py, and runs install.ps1 in
# child pwsh processes against them through the MISTRAL_REVIEW_* override
# hooks. It covers the happy paths (pinned stable version, pinned exact
# prerelease version with release-metadata verification, stable resolution,
# native architecture detection) and the failure modes -- checksum mismatch,
# missing checksum entry, missing checksums.txt, invalid version, pin
# metadata mismatches (draft, prerelease-flag mismatch both directions, tag
# mismatch, missing release), a prerelease /releases/latest response,
# unsupported platform -- asserting that a failed install never replaces an
# existing binary. On real Windows it also verifies the user PATH update.
#
# Runs on windows-latest (CI) and on any OS with pwsh + python installed:
#   pwsh -NoProfile -File tests/install/run.ps1
#
# Note: keep this file ASCII-only (Windows PowerShell 5.1 ANSI reading).

$ErrorActionPreference = "Stop"

$RepoRoot = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
$InstallScript = Join-Path $RepoRoot "install.ps1"
$FixtureServer = Join-Path $PSScriptRoot "fixture_server.py"

function Test-StoreAlias([string]$Path) {
    # Microsoft Store app execution aliases (....\WindowsApps\python3.exe)
    # open the Store or exit silently instead of running Python. Never execute
    # them: skip without probing. The reparse-point check is Windows-only:
    # on Unix, .NET flags ordinary symlinks (Homebrew shims) as reparse points.
    if ($Path -like "*\Microsoft\WindowsApps\*") { return $true }
    $isWindowsHost = ($PSVersionTable.PSEdition -eq "Desktop") -or ($IsWindows -eq $true)
    if (-not $isWindowsHost) { return $false }
    try {
        $attrs = [IO.File]::GetAttributes($Path)
        return (($attrs -band [IO.FileAttributes]::ReparsePoint) -ne 0)
    } catch {
        return $false
    }
}

function Test-Python3Candidate([string]$Exe) {
    # Validates a real Python 3 interpreter by running a bounded version probe
    # in a child process: exit code 0 and major version 3 on stdout. The wait
    # is bounded so a candidate that hangs cannot stall the whole suite.
    $probeDir = Join-Path ([IO.Path]::GetTempPath()) ("mistral-review-pyprobe-" + [guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $probeDir | Out-Null
    try {
        $outFile = Join-Path $probeDir "stdout.txt"
        $errFile = Join-Path $probeDir "stderr.txt"
        $p = Start-Process -FilePath $Exe `
            -ArgumentList @("-c", "`"import sys; print(sys.version_info[0])`"") `
            -PassThru -NoNewWindow `
            -RedirectStandardOutput $outFile -RedirectStandardError $errFile
        $exited = $false
        for ($j = 0; $j -lt 100; $j++) {
            $p.Refresh()
            if ($p.HasExited) { $exited = $true; break }
            Start-Sleep -Milliseconds 100
        }
        if (-not $exited) {
            Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
            return $false
        }
        if ($p.ExitCode -ne 0) { return $false }
        if (-not (Test-Path $outFile)) { return $false }
        return (([IO.File]::ReadAllText($outFile).Trim()) -eq "3")
    } catch {
        return $false
    } finally {
        Remove-Item -Recurse -Force -Path $probeDir -ErrorAction SilentlyContinue
    }
}

$Python = $null
$pythonNotes = @()
foreach ($candidate in @("python3", "python")) {
    # -All: the first PATH match can be a Store alias shadowing a real install.
    foreach ($cmd in @(Get-Command $candidate -CommandType Application -All -ErrorAction SilentlyContinue)) {
        $exe = $cmd.Source
        if (Test-StoreAlias $exe) {
            $pythonNotes += "$candidate`: $exe is a Microsoft Store alias (skipped)"
            continue
        }
        if (Test-Python3Candidate $exe) { $Python = $exe; break }
        $pythonNotes += "$candidate`: $exe failed the Python 3 version probe"
    }
    if ($Python) { break }
}
if (-not $Python) {
    $detail = ""
    if ($pythonNotes.Count -gt 0) { $detail = "`n" + ($pythonNotes -join "`n") }
    throw "run.ps1: a real Python 3 interpreter is required (fixture server).$detail"
}

$PwshExe = (Get-Process -Id $PID).Path
$IsRealWindows = ($PSVersionTable.PSEdition -eq "Desktop") -or ($IsWindows -eq $true)

$NativeArch = switch ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture) {
    "X64"   { "amd64" }
    "Arm64" { "arm64" }
    default { throw "run.ps1: unsupported test host architecture: $_" }
}

$Tmp = Join-Path ([IO.Path]::GetTempPath()) ("mistral-review-install-test-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $Tmp | Out-Null
$serverProcess = $null

$script:Pass = 0
$script:Fail = 0

function Assert([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

function Test-Case([string]$Name, [scriptblock]$Body) {
    Write-Host "--- $Name"
    try {
        & $Body
        $script:Pass++
        Write-Host "ok   - $Name"
    } catch {
        $script:Fail++
        Write-Host "FAIL - $Name`: $($_.Exception.Message)" -ForegroundColor Red
    }
}

function New-FixtureArchive([string]$Version, [string]$Platform, [string]$DestDir) {
    $stage = Join-Path $Tmp "stage-$Version-$Platform"
    if (Test-Path $stage) { Remove-Item -Recurse -Force $stage }
    New-Item -ItemType Directory -Path $stage, $DestDir -Force | Out-Null
    $content = "@echo off`nrem mistral-review fixture $Version $Platform`n"
    [IO.File]::WriteAllText((Join-Path $stage "mistral-review.exe"), $content)
    $zip = Join-Path $DestDir "mistral-review_${Version}_${Platform}.zip"
    Compress-Archive -Path (Join-Path $stage "mistral-review.exe") -DestinationPath $zip -Force
}

function Write-FixtureChecksums([string]$Dir) {
    $lines = @()
    foreach ($f in (Get-ChildItem -Path $Dir -Filter "*.zip")) {
        $hash = (Get-FileHash -Path $f.FullName -Algorithm SHA256).Hash.ToLowerInvariant()
        $lines += "$hash  $($f.Name)"
    }
    Assert ($lines.Count -gt 0) "no archives to checksum in $Dir"
    [IO.File]::WriteAllLines((Join-Path $Dir "checksums.txt"), [string[]]$lines)
}

function Invoke-Installer([string]$CaseDir, [hashtable]$Env) {
    # Runs install.ps1 in a child pwsh so its exit code is observable and its
    # `exit` cannot kill this runner. MISTRAL_REVIEW_* variables are set for
    # the child only, then restored.
    New-Item -ItemType Directory -Path (Join-Path $CaseDir "home") -Force | Out-Null
    $keys = @("MISTRAL_REVIEW_VERSION", "MISTRAL_REVIEW_INSTALL_DIR", "MISTRAL_REVIEW_BASE_URL",
              "MISTRAL_REVIEW_API_URL", "MISTRAL_REVIEW_OS", "MISTRAL_REVIEW_ARCH")
    $saved = @{}
    foreach ($k in $keys) {
        $saved[$k] = [Environment]::GetEnvironmentVariable($k)
        [Environment]::SetEnvironmentVariable($k, $null)
    }
    foreach ($k in $Env.Keys) { [Environment]::SetEnvironmentVariable($k, [string]$Env[$k]) }
    try {
        $stdout = Join-Path $CaseDir "stdout.log"
        $stderr = Join-Path $CaseDir "stderr.log"
        $p = Start-Process -FilePath $PwshExe `
            -ArgumentList @("-NoProfile", "-File", "`"$InstallScript`"") `
            -Wait -PassThru -NoNewWindow `
            -RedirectStandardOutput $stdout -RedirectStandardError $stderr
        $output = ""
        if (Test-Path $stdout) { $output += Get-Content $stdout -Raw }
        if (Test-Path $stderr) { $output += Get-Content $stderr -Raw }
        [IO.File]::WriteAllText((Join-Path $CaseDir "output.log"), $output)
        return @{ ExitCode = $p.ExitCode; Output = $output }
    } finally {
        foreach ($k in $keys) { [Environment]::SetEnvironmentVariable($k, $saved[$k]) }
    }
}

function Read-BoundedFile([string]$Path, [int]$MaxChars = 2000) {
    # Reads at most $MaxChars characters of a log file so failure reports
    # stay bounded in CI output.
    if (-not (Test-Path $Path)) { return "" }
    try {
        $text = [IO.File]::ReadAllText($Path)
        if ($text.Length -le $MaxChars) { return $text.Trim() }
        return ($text.Substring(0, $MaxChars).Trim() + " ...<truncated>")
    } catch {
        return ""
    }
}

try {
    # ---- fixture generation ----------------------------------------------------
    $Fix = Join-Path $Tmp "fixtures"
    foreach ($v in @("1.2.3", "1.2.4", "1.3.0-rc.1")) {
        foreach ($p in @("windows_amd64", "windows_arm64")) {
            New-FixtureArchive $v $p (Join-Path $Fix "ok/v$v")
        }
        Write-FixtureChecksums (Join-Path $Fix "ok/v$v")
    }
    [IO.File]::WriteAllText((Join-Path $Fix "latest.txt"), "1.2.4")

    # Exact-tag release metadata for pin verification, served at
    # /api/repos/mistral-review/cli/releases/tags/<tag> from
    # <root>/meta/<tag>.json.
    New-Item -ItemType Directory -Path (Join-Path $Fix "meta") -Force | Out-Null
    $metaRows = @(
        @{ Tag = "v1.2.3";      Draft = $false; Pre = $false; Name = "" },
        @{ Tag = "v1.3.0-rc.1"; Draft = $false; Pre = $true;  Name = "" },
        @{ Tag = "v9.9.9";      Draft = $false; Pre = $true;  Name = "" },     # a stable pin must refuse a prerelease-flagged release
        @{ Tag = "v8.8.8-rc.1"; Draft = $false; Pre = $false; Name = "" },     # a prerelease pin must refuse stable-flagged metadata
        @{ Tag = "v7.7.7";      Draft = $true;  Pre = $false; Name = "" },     # drafts are always refused
        @{ Tag = "v6.6.6";      Draft = $false; Pre = $false; Name = "v9.9.9" } # tag mismatch: the metadata names another tag
    )
    foreach ($row in $metaRows) {
        $name = if ($row.Name) { $row.Name } else { $row.Tag }
        $draftJson = if ($row.Draft) { "true" } else { "false" }
        $preJson = if ($row.Pre) { "true" } else { "false" }
        $json = '{{"tag_name": "{0}", "draft": {1}, "prerelease": {2}}}' -f $name, $draftJson, $preJson
        [IO.File]::WriteAllText((Join-Path $Fix "meta/$($row.Tag).json"), $json)
    }
    # v5.5.5 deliberately has NO metadata file: the API answers 404.

    # tampered: original checksums.txt, but the windows_amd64 archive was
    # modified afterwards -- any install of that asset must fail SHA256.
    Copy-Item -Recurse (Join-Path $Fix "ok/v1.2.3") (Join-Path $Fix "tampered/v1.2.3")
    [IO.File]::AppendAllText((Join-Path $Fix "tampered/v1.2.3/mistral-review_1.2.3_windows_amd64.zip"), "tampered")

    # noentry: checksums.txt that only lists the windows_arm64 asset.
    Copy-Item -Recurse (Join-Path $Fix "ok/v1.2.3") (Join-Path $Fix "noentry/v1.2.3")
    $noEntryPath = Join-Path $Fix "noentry/v1.2.3/checksums.txt"
    $kept = @(Get-Content $noEntryPath | Where-Object { $_ -match "windows_arm64" })
    [IO.File]::WriteAllLines($noEntryPath, [string[]]$kept)

    # nochecksums: archives without any checksums.txt (404 on download).
    Copy-Item -Recurse (Join-Path $Fix "ok/v1.2.3") (Join-Path $Fix "nochecksums/v1.2.3")
    Remove-Item (Join-Path $Fix "nochecksums/v1.2.3/checksums.txt")

    # ---- fixture server ----------------------------------------------------------
    # Hardened startup, mirroring tests/install/run.sh: the server stderr is
    # captured (bounded) so a startup failure is diagnosable in CI logs, the
    # process is checked for early exit on every poll, the port file is only
    # trusted once it holds a valid port (fixture_server.py creates the file
    # before writing the port, so an empty file can be observed), and loopback
    # HTTP readiness is probed before any test runs.
    $portFile = Join-Path $Tmp "port"
    $serverErrFile = Join-Path $Tmp "fixture_server.err"
    $serverProcess = Start-Process -FilePath $Python `
        -ArgumentList @("`"$FixtureServer`"", "--root", "`"$Fix`"", "--port-file", "`"$portFile`"") `
        -PassThru -NoNewWindow `
        -RedirectStandardError $serverErrFile
    $port = $null
    $ready = $false
    for ($i = 0; $i -lt 100; $i++) {
        $serverProcess.Refresh()
        if ($serverProcess.HasExited) {
            throw "run.ps1: fixture server exited early (code $($serverProcess.ExitCode)): $(Read-BoundedFile $serverErrFile)"
        }
        if (Test-Path $portFile) {
            # Empty-file race: the file can exist before the port is written.
            $raw = ""
            try {
                $raw = [IO.File]::ReadAllText($portFile).Trim()
            } catch {
                # Unreadable yet (mid-write): keep polling.
            }
            if ($raw.Length -gt 0) {
                $portNum = 0
                if (-not [int]::TryParse($raw, [ref]$portNum) -or $portNum -lt 1 -or $portNum -gt 65535) {
                    throw "run.ps1: fixture server wrote an invalid port: '$raw'"
                }
                $port = $portNum
                try {
                    $probe = Invoke-WebRequest -Uri "http://127.0.0.1:$port/api/repos/mistral-review/cli/releases/latest" `
                        -UseBasicParsing -TimeoutSec 2 -ErrorAction Stop
                    if ($probe.StatusCode -eq 200) { $ready = $true; break }
                } catch {
                    # Bound but not serving yet: keep polling within the bound.
                }
            }
        }
        Start-Sleep -Milliseconds 100
    }
    if (-not $ready) {
        throw "run.ps1: fixture server did not become ready within 10s (valid port file + loopback HTTP probe): $(Read-BoundedFile $serverErrFile)"
    }
    $Base = "http://127.0.0.1:$port"
    $Api = "$Base/api/repos/mistral-review/cli"

    # ---- tests ---------------------------------------------------------------------
    # MISTRAL_REVIEW_OS=windows is always set: on real Windows it is a no-op,
    # on other hosts it exercises the documented test hook.

    Test-Case "happy path: pinned version, native architecture detection" {
        $T = Join-Path $Tmp "t-happy-pinned"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.2.3"
            MISTRAL_REVIEW_OS          = "windows"
        }
        Assert ($r.ExitCode -eq 0) "exit code $($r.ExitCode): $($r.Output)"
        $installed = Join-Path $T "bin/mistral-review.exe"
        Assert (Test-Path $installed) "binary was not installed"
        $expected = "@echo off`nrem mistral-review fixture 1.2.3 windows_$NativeArch`n"
        Assert (([IO.File]::ReadAllText($installed)) -eq $expected) "installed binary differs from the windows_$NativeArch fixture"
    }

    Test-Case "happy path: stable resolves the latest release" {
        $T = Join-Path $Tmp "t-stable"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_OS          = "windows"
        }
        Assert ($r.ExitCode -eq 0) "exit code $($r.ExitCode): $($r.Output)"
        $installed = Join-Path $T "bin/mistral-review.exe"
        Assert (Test-Path $installed) "binary was not installed"
        $expected = "@echo off`nrem mistral-review fixture 1.2.4 windows_$NativeArch`n"
        Assert (([IO.File]::ReadAllText($installed)) -eq $expected) "stable resolution did not install the latest fixture (1.2.4)"
    }

    Test-Case "happy path: exact prerelease pin installs with metadata verification" {
        $T = Join-Path $Tmp "t-happy-pinned-prerelease"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.3.0-rc.1"
            MISTRAL_REVIEW_OS          = "windows"
        }
        Assert ($r.ExitCode -eq 0) "exit code $($r.ExitCode): $($r.Output)"
        $installed = Join-Path $T "bin/mistral-review.exe"
        Assert (Test-Path $installed) "binary was not installed"
        $expected = "@echo off`nrem mistral-review fixture 1.3.0-rc.1 windows_$NativeArch`n"
        Assert (([IO.File]::ReadAllText($installed)) -eq $expected) "installed binary differs from the windows_$NativeArch prerelease fixture"
        Assert ($r.Output -match "verifying release metadata for v1.3.0-rc.1") "no metadata verification in the output: $($r.Output)"
    }

    Test-Case "pin metadata mismatches and missing releases are refused" {
        $rows = @(
            @{ Version = "8.8.8-rc.1"; Want = "not marked as a prerelease" },
            @{ Version = "9.9.9";      Want = "marked as a prerelease" },
            @{ Version = "7.7.7";      Want = "draft" },
            @{ Version = "6.6.6";      Want = "tag mismatch" },
            @{ Version = "5.5.5";      Want = "could not verify release" }
        )
        foreach ($row in $rows) {
            $T = Join-Path $Tmp "t-pinmeta-$($row.Version)"
            New-Item -ItemType Directory -Path (Join-Path $T "bin") -Force | Out-Null
            $existing = Join-Path $T "bin/mistral-review.exe"
            [IO.File]::WriteAllText($existing, "OLD-BINARY")
            $r = Invoke-Installer $T @{
                MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
                MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
                MISTRAL_REVIEW_API_URL     = $Api
                MISTRAL_REVIEW_VERSION     = $row.Version
                MISTRAL_REVIEW_OS          = "windows"
            }
            Assert ($r.ExitCode -ne 0) "pin $($row.Version) was accepted despite bad metadata"
            Assert ($r.Output -match [regex]::Escape($row.Want)) "pin $($row.Version): no '$($row.Want)' error in the output: $($r.Output)"
            Assert (([IO.File]::ReadAllText($existing)) -eq "OLD-BINARY") "pin $($row.Version): the existing installation was replaced on failure"
        }
    }

    Test-Case "automatic latest refuses a prerelease response" {
        # The automatic path must refuse a prerelease (or draft)
        # /releases/latest response. This needs its own fixture root because
        # latest.json overrides the response for the whole server, so a
        # second loopback server runs for this test only.
        $T = Join-Path $Tmp "t-latest-prerelease"
        $root2 = Join-Path $T "root"
        New-Item -ItemType Directory -Path $root2 -Force | Out-Null
        [IO.File]::WriteAllText((Join-Path $root2 "latest.txt"), "9.9.9")
        [IO.File]::WriteAllText((Join-Path $root2 "latest.json"), '{"tag_name": "v9.9.9-rc.1", "draft": false, "prerelease": true}')
        $portFile2 = Join-Path $T "port"
        $proc2 = Start-Process -FilePath $Python `
            -ArgumentList @("`"$FixtureServer`"", "--root", "`"$root2`"", "--port-file", "`"$portFile2`"") `
            -PassThru -NoNewWindow
        try {
            $port2 = $null
            for ($i = 0; $i -lt 100; $i++) {
                $proc2.Refresh()
                if ($proc2.HasExited) { throw "second fixture server exited early (code $($proc2.ExitCode))" }
                if (Test-Path $portFile2) {
                    $raw = ""
                    try { $raw = [IO.File]::ReadAllText($portFile2).Trim() } catch { }
                    if ($raw.Length -gt 0) { $port2 = $raw; break }
                }
                Start-Sleep -Milliseconds 100
            }
            Assert ($null -ne $port2) "second fixture server did not start"
            $r = Invoke-Installer $T @{
                MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
                MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
                MISTRAL_REVIEW_API_URL     = "http://127.0.0.1:$port2/api/repos/mistral-review/cli"
                MISTRAL_REVIEW_OS          = "windows"
            }
            Assert ($r.ExitCode -ne 0) "installer succeeded on a prerelease latest response"
            Assert ($r.Output -match "draft or prerelease") "no draft/prerelease refusal in the output: $($r.Output)"
            Assert (-not (Test-Path (Join-Path $T "bin/mistral-review.exe"))) "a binary was installed despite the refusal"
        } finally {
            Stop-Process -Id $proc2.Id -Force -ErrorAction SilentlyContinue
        }
    }

    Test-Case "checksum mismatch refuses and keeps the existing install" {
        $T = Join-Path $Tmp "t-tampered"
        New-Item -ItemType Directory -Path (Join-Path $T "bin") -Force | Out-Null
        $existing = Join-Path $T "bin/mistral-review.exe"
        [IO.File]::WriteAllText($existing, "OLD-BINARY")
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/tampered/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.2.3"
            MISTRAL_REVIEW_OS          = "windows"
            MISTRAL_REVIEW_ARCH        = "amd64"
        }
        Assert ($r.ExitCode -ne 0) "installer succeeded on a tampered archive"
        Assert ($r.Output -match "SHA256 mismatch") "no checksum error in the output: $($r.Output)"
        Assert (([IO.File]::ReadAllText($existing)) -eq "OLD-BINARY") "the existing installation was replaced on failure"
    }

    Test-Case "missing checksum entry refuses" {
        $T = Join-Path $Tmp "t-noentry"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/noentry/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.2.3"
            MISTRAL_REVIEW_OS          = "windows"
            MISTRAL_REVIEW_ARCH        = "amd64"
        }
        Assert ($r.ExitCode -ne 0) "installer succeeded without a checksum entry"
        Assert ($r.Output -match "no entry") "no 'no entry' error in the output: $($r.Output)"
        Assert (-not (Test-Path (Join-Path $T "bin/mistral-review.exe"))) "a binary was installed despite the failure"
    }

    Test-Case "missing checksums.txt refuses" {
        $T = Join-Path $Tmp "t-nochecksums"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/nochecksums/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.2.3"
            MISTRAL_REVIEW_OS          = "windows"
            MISTRAL_REVIEW_ARCH        = "amd64"
        }
        Assert ($r.ExitCode -ne 0) "installer succeeded without checksums.txt"
        Assert ($r.Output -match "checksums.txt") "no checksums.txt error in the output: $($r.Output)"
        Assert (-not (Test-Path (Join-Path $T "bin/mistral-review.exe"))) "a binary was installed despite the failure"
    }

    Test-Case "invalid versions are refused" {
        foreach ($bad in @("1.2", "v1.2.3", "latest", "1.2.3-", "1.2.3-rc..1", "1.2.3-01", "1.2.3-rc.1+build", "01.2.3", "1.2.03")) {
            $T = Join-Path $Tmp "t-invalid-$bad"
            $r = Invoke-Installer $T @{
                MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
                MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
                MISTRAL_REVIEW_API_URL     = $Api
                MISTRAL_REVIEW_VERSION     = $bad
                MISTRAL_REVIEW_OS          = "windows"
            }
            Assert ($r.ExitCode -ne 0) "version '$bad' was accepted"
            Assert ($r.Output -match "invalid version") "no 'invalid version' error for '$bad': $($r.Output)"
        }
    }

    Test-Case "unsupported architecture is refused" {
        $T = Join-Path $Tmp "t-badarch"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.2.3"
            MISTRAL_REVIEW_OS          = "windows"
            MISTRAL_REVIEW_ARCH        = "riscv64"
        }
        Assert ($r.ExitCode -ne 0) "unsupported architecture was accepted"
        Assert ($r.Output -match "unsupported architecture") "no architecture error in the output: $($r.Output)"
    }

    Test-Case "non-windows OS is refused" {
        $T = Join-Path $Tmp "t-bados"
        $r = Invoke-Installer $T @{
            MISTRAL_REVIEW_INSTALL_DIR = Join-Path $T "bin"
            MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
            MISTRAL_REVIEW_API_URL     = $Api
            MISTRAL_REVIEW_VERSION     = "1.2.3"
            MISTRAL_REVIEW_OS          = "freebsd"
        }
        Assert ($r.ExitCode -ne 0) "non-windows OS was accepted"
        Assert ($r.Output -match "only installs windows archives") "no OS error in the output: $($r.Output)"
    }

    if ($IsRealWindows) {
        Test-Case "user PATH is updated without admin rights" {
            $T = Join-Path $Tmp "t-path"
            $dir = Join-Path $T "bin"
            $normalizedDir = $dir.TrimEnd('\')
            $originalPath = [Environment]::GetEnvironmentVariable("Path", "User")
            try {
                # Guarantee at least one pre-existing entry, then require the
                # complete value to be that exact input plus one install dir.
                $sentinel = Join-Path $T "existing-tools"
                $beforePath = if ($originalPath) { "$originalPath;$sentinel" } else { $sentinel }
                [Environment]::SetEnvironmentVariable("Path", $beforePath, "User")
                $r = Invoke-Installer $T @{
                    MISTRAL_REVIEW_INSTALL_DIR = $dir
                    MISTRAL_REVIEW_BASE_URL    = "$Base/ok/releases/download"
                    MISTRAL_REVIEW_API_URL     = $Api
                    MISTRAL_REVIEW_VERSION     = "1.2.3"
                    MISTRAL_REVIEW_OS          = "windows"
                }
                Assert ($r.ExitCode -eq 0) "exit code $($r.ExitCode): $($r.Output)"
                $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
                $expectedPath = "$beforePath;$normalizedDir"
                Assert ($userPath -ceq $expectedPath) "user PATH did not preserve every original entry and append exactly the install directory"
                $matching = @($userPath -split ';' | Where-Object { $_.TrimEnd('\') -ieq $normalizedDir })
                Assert ($matching.Count -eq 1) "expected exactly one install directory entry, got $($matching.Count)"
                Assert ($matching[0] -ceq $normalizedDir) "PATH entry '$($matching[0])' does not exactly match '$normalizedDir'"
            } finally {
                [Environment]::SetEnvironmentVariable("Path", $originalPath, "User")
            }
            Assert (([Environment]::GetEnvironmentVariable("Path", "User")) -ceq $originalPath) "user PATH cleanup did not restore the original value"
        }
    } else {
        Write-Host "--- user PATH update test skipped (not running on Windows)"
    }

    Write-Host ""
    Write-Host "install.ps1 tests: passed $script:Pass, failed $script:Fail"
    if ($script:Fail -gt 0) { exit 1 }
    exit 0
} finally {
    if ($serverProcess) { Stop-Process -Id $serverProcess.Id -Force -ErrorAction SilentlyContinue }
    Remove-Item -Recurse -Force -Path $Tmp -ErrorAction SilentlyContinue
}
