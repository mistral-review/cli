# install.ps1 -- user-space installer for mistral-review CLI release binaries (Windows).
#
# Usage, from PowerShell:
#   irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
#   $env:MISTRAL_REVIEW_VERSION = "1.2.3"; irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
#   pwsh -NoProfile -File install.ps1 -Version 1.2.3      # local copy
#
# Guarantees:
#   - no administrator rights: installs into
#     $env:LOCALAPPDATA\Programs\mistral-review by default;
#   - "stable" (latest GitHub release) or a pinned version: a stable X.Y.Z or
#     an exact strict semver prerelease (X.Y.Z-suffix, for example
#     0.3.0-rc.1) -- prereleases are EXACT PINS ONLY, never automatic
#     candidates;
#   - every explicit pin is verified against the official release metadata
#     before anything is downloaded: the exact tag must exist and match,
#     drafts are always refused, and the release's prerelease flag must be
#     consistent with the requested suffix (a stable pin can never consume a
#     prerelease release, and a prerelease pin requires metadata marked
#     prerelease);
#   - windows/amd64 and windows/arm64, detected automatically;
#   - SHA256 is verified against the release's checksums.txt BEFORE
#     extraction; any failure (download, missing entry, mismatch, corrupt
#     archive) aborts and leaves any existing installation untouched -- the
#     new binary is moved into place only after every check passed (staged
#     copy + rename);
#   - adds the install directory to the USER PATH (no admin) unless
#     -NoPathUpdate is passed.
#
# Environment overrides (also used by tests/install/run.ps1 with local
# fixtures -- no network):
#   MISTRAL_REVIEW_VERSION      pinned version X.Y.Z or exact prerelease
#                               X.Y.Z-suffix (default: stable)
#   MISTRAL_REVIEW_INSTALL_DIR  install directory
#   MISTRAL_REVIEW_BASE_URL     release download base
#                               (default: https://github.com/mistral-review/cli/releases/download)
#   MISTRAL_REVIEW_API_URL      repo API URL used to resolve "stable"
#                               (default: https://api.github.com/repos/mistral-review/cli)
#   MISTRAL_REVIEW_OS           platform override, must be "windows" (test hook)
#   MISTRAL_REVIEW_ARCH         architecture override, amd64|arm64 (test hook)
#
# Note: keep this file ASCII-only -- Windows PowerShell 5.1 reads scripts
# without a BOM as ANSI.
[CmdletBinding()]
param(
    [string]$Version = "stable",
    [string]$InstallDir = "",
    [switch]$NoPathUpdate
)

function Fail([string]$Message) {
    # The catch block adds the "install.ps1: error:" prefix once, for Fail
    # messages and raw runtime errors alike.
    throw $Message
}

$exitCode = 1
$work = $null
$staged = $null
$previousErrorActionPreference = $ErrorActionPreference
try {
    # Stop on the first error inside the installer only. The caller's
    # preference is restored in `finally` -- this matters when the script is
    # piped through `irm | iex`, which runs in the caller's session.
    $ErrorActionPreference = "Stop"
    # ---- platform (checked first so non-Windows hosts get a clear message) ----
    $isRealWindows = ($PSVersionTable.PSEdition -eq "Desktop") -or ($IsWindows -eq $true)
    if (-not $isRealWindows -and -not $env:MISTRAL_REVIEW_OS) {
        Fail "install.ps1 targets Windows; on macOS/Linux use install.sh"
    }
    $os = if ($env:MISTRAL_REVIEW_OS) { $env:MISTRAL_REVIEW_OS } else { "windows" }
    if ($os -ne "windows") {
        Fail "install.ps1 only installs windows archives (got OS '$os')"
    }
    $arch = if ($env:MISTRAL_REVIEW_ARCH) {
        $env:MISTRAL_REVIEW_ARCH
    } else {
        switch ([System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture) {
            "X64"   { "amd64" }
            "Arm64" { "arm64" }
            default { Fail "unsupported architecture: $_ (supported: amd64, arm64)" }
        }
    }
    if ($arch -notin @("amd64", "arm64")) {
        Fail "unsupported architecture: $arch (supported: amd64, arm64)"
    }

    # ---- configuration ---------------------------------------------------------
    if (-not $PSBoundParameters.ContainsKey("Version") -and $env:MISTRAL_REVIEW_VERSION) {
        $Version = $env:MISTRAL_REVIEW_VERSION
    }
    if (-not $InstallDir) {
        if ($env:MISTRAL_REVIEW_INSTALL_DIR) {
            $InstallDir = $env:MISTRAL_REVIEW_INSTALL_DIR
        } elseif ($env:LOCALAPPDATA) {
            $InstallDir = Join-Path $env:LOCALAPPDATA "Programs\mistral-review"
        } else {
            Fail "LOCALAPPDATA is not set; pass -InstallDir or set MISTRAL_REVIEW_INSTALL_DIR"
        }
    }
    $BaseUrl = if ($env:MISTRAL_REVIEW_BASE_URL) {
        $env:MISTRAL_REVIEW_BASE_URL
    } else {
        "https://github.com/mistral-review/cli/releases/download"
    }
    $ApiUrl = if ($env:MISTRAL_REVIEW_API_URL) {
        $env:MISTRAL_REVIEW_API_URL
    } else {
        "https://api.github.com/repos/mistral-review/cli"
    }

    # ---- version ----------------------------------------------------------------
    # Automatic resolution is STABLE-ONLY: /releases/latest excludes drafts
    # and prereleases server-side, and the flags plus the tag shape are
    # re-checked here (defense in depth). An explicit pin may additionally
    # carry a strict semver prerelease suffix and is verified against the
    # official release metadata below before anything is downloaded.
    $pinned = $false
    if ($Version -eq "stable" -or -not $Version) {
        Write-Host "install.ps1: resolving the latest stable release via $ApiUrl/releases/latest"
        $release = Invoke-RestMethod -Uri "$ApiUrl/releases/latest" -UserAgent "mistral-review-install"
        if ($release.draft -eq $true -or $release.prerelease -eq $true) {
            Fail "the latest release $($release.tag_name) is a draft or prerelease; automatic resolution installs stable releases only -- pin an exact version explicitly"
        }
        $Version = [string]$release.tag_name
        if ($Version.StartsWith("v")) { $Version = $Version.Substring(1) }
        if ($Version.Contains("-")) {
            Fail "the latest release tag carries a prerelease suffix; automatic resolution installs stable releases only -- pin an exact version explicitly"
        }
        Write-Host "install.ps1: latest stable release is $Version"
    } else {
        $pinned = $true
    }

    # Strict version shape: a strict stable X.Y.Z (no leading zeros in any
    # core component), or a strict semver prerelease X.Y.Z-suffix --
    # dot-separated non-empty [0-9A-Za-z-] identifiers, no leading zeros on
    # purely numeric identifiers, no build metadata. The same grammar is
    # enforced by every pin acceptance point (installer, self-update,
    # setup/update --release-version, Fetch).
    if ($Version.Contains("+")) {
        Fail "invalid version '$Version' (build metadata is not allowed)"
    }
    $isStable = $Version -match '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
    $isPrereleaseShape = $Version -match '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*$'
    if (-not $isStable -and -not $isPrereleaseShape) {
        Fail "invalid version '$Version' (expected strict X.Y.Z or a strict prerelease X.Y.Z-suffix)"
    }
    if ($isPrereleaseShape -and -not $isStable) {
        # Semver 2.0.0 section 9: purely numeric prerelease identifiers must
        # not carry leading zeros.
        $suffix = $Version.Substring($Version.IndexOf("-") + 1)
        foreach ($ident in ($suffix -split '\.')) {
            if ($ident -notmatch '^[0-9A-Za-z-]+$') {
                Fail "invalid version '$Version' (malformed prerelease identifier '$ident')"
            }
            if ($ident -match '^[0-9]+$' -and $ident.Length -gt 1 -and $ident.StartsWith("0")) {
                Fail "invalid version '$Version' (numeric prerelease identifier '$ident' has a leading zero)"
            }
        }
    }

    # An explicit pin is verified against the official release metadata
    # before anything is downloaded: the exact tag must exist and match,
    # drafts are always refused, and the release's prerelease flag must be
    # consistent with the requested version suffix.
    if ($pinned) {
        Write-Host "install.ps1: verifying release metadata for v$Version via $ApiUrl/releases/tags/v$Version"
        try {
            $meta = Invoke-RestMethod -Uri "$ApiUrl/releases/tags/v$Version" -UserAgent "mistral-review-install"
        } catch {
            Fail "could not verify release v$Version via the API (does the release exist? check the version and MISTRAL_REVIEW_API_URL)"
        }
        if ([string]$meta.tag_name -ne "v$Version") {
            Fail "release metadata tag mismatch for v$Version (the API returned '$($meta.tag_name)'); refusing unverifiable metadata"
        }
        if ($meta.draft -eq $true) {
            Fail "release v$Version is a draft; drafts are never installed"
        }
        $wantPrerelease = $Version.Contains("-")
        if ($wantPrerelease -and -not ($meta.prerelease -eq $true)) {
            Fail "release v$Version is not marked as a prerelease; a prerelease pin requires release metadata marked prerelease -- refusing mismatched metadata"
        }
        if (-not $wantPrerelease -and ($meta.prerelease -eq $true)) {
            Fail "release v$Version is marked as a prerelease; a stable pin cannot consume a prerelease release -- pin the exact prerelease version explicitly instead"
        }
    }
    $asset = "mistral-review_${Version}_${os}_${arch}.zip"

    # ---- workspace ----------------------------------------------------------------
    $work = Join-Path ([IO.Path]::GetTempPath()) ("mistral-review-install-" + [guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $work | Out-Null

    # ---- checksums (mandatory, before anything is installed) ----------------------
    Write-Host "install.ps1: downloading checksums.txt for v$Version"
    $checksumsPath = Join-Path $work "checksums.txt"
    try {
        Invoke-WebRequest -Uri "$BaseUrl/v$Version/checksums.txt" -OutFile $checksumsPath -UserAgent "mistral-review-install"
    } catch {
        Fail "could not download checksums.txt for v$Version (does the release exist?)"
    }
    $expected = $null
    foreach ($line in (Get-Content -Path $checksumsPath)) {
        if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(\S+)\s*$' -and $Matches[2] -eq $asset) {
            $expected = $Matches[1].ToLowerInvariant()
            break
        }
    }
    if (-not $expected) { Fail "checksums.txt has no entry for $asset" }

    # ---- archive download + SHA256 verification ------------------------------------
    Write-Host "install.ps1: downloading $asset"
    $archivePath = Join-Path $work $asset
    try {
        Invoke-WebRequest -Uri "$BaseUrl/v$Version/$asset" -OutFile $archivePath -UserAgent "mistral-review-install"
    } catch {
        Fail "could not download $asset"
    }
    $actual = (Get-FileHash -Path $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $expected) {
        Fail "SHA256 mismatch for ${asset}: expected $expected, got $actual -- aborting; any existing installation was left untouched"
    }
    Write-Host "install.ps1: SHA256 verified"

    # ---- extraction (only after verification) ---------------------------------------
    $extractDir = Join-Path $work "extract"
    Expand-Archive -Path $archivePath -DestinationPath $extractDir -Force
    $bin = Get-ChildItem -Path $extractDir -Recurse -File -Filter "mistral-review.exe" |
        Select-Object -First 1
    if (-not $bin) { Fail "no mistral-review.exe found inside $asset" }

    # ---- install (the only step that touches the destination) ------------------------
    Write-Host "install.ps1: installing to $InstallDir"
    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    $staged = Join-Path $InstallDir (".mistral-review.new." + [guid]::NewGuid().ToString("N") + ".exe")
    Copy-Item -Path $bin.FullName -Destination $staged
    Move-Item -Path $staged -Destination (Join-Path $InstallDir "mistral-review.exe") -Force
    $staged = $null
    Write-Host "install.ps1: installed mistral-review $Version to $(Join-Path $InstallDir 'mistral-review.exe')"

    # ---- PATH (user scope, no admin) --------------------------------------------------
    if ($isRealWindows -and -not $NoPathUpdate) {
        $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
        $normalized = $InstallDir.TrimEnd('\')
        $present = $false
        foreach ($entry in ($userPath -split ';')) {
            if ($entry.TrimEnd('\') -ieq $normalized) { $present = $true; break }
        }
        if (-not $present) {
            $newPath = if ($userPath) { "$userPath;$normalized" } else { $normalized }
            [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
            Write-Host "install.ps1: added $normalized to your user PATH -- restart your terminal to pick it up"
        } else {
            Write-Host "install.ps1: $normalized is already on your user PATH"
        }
    }

    $exitCode = 0
} catch {
    Write-Host "install.ps1: error: $($_.Exception.Message)" -ForegroundColor Red
} finally {
    $ErrorActionPreference = $previousErrorActionPreference
    if ($staged) { Remove-Item -Path $staged -Force -ErrorAction SilentlyContinue }
    if ($work) { Remove-Item -Recurse -Force -Path $work -ErrorAction SilentlyContinue }
}

# Propagate the exit code only when running as a script file
# (pwsh -File install.ps1). When the script is piped through `irm | iex`,
# $PSCommandPath is empty and `exit` would close the user's interactive
# PowerShell session -- surface the failure as an error record instead.
if ($PSCommandPath) {
    exit $exitCode
}
if ($exitCode -ne 0) {
    Write-Error "install.ps1: installation failed (see the error message above)"
}
