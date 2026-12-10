$ErrorActionPreference = 'Stop'
try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
} catch {
}

$Repo = $env:PXS_REPO
if (-not $Repo) { $Repo = 'proxystacksLab/pxs' }

$Version = $env:PXS_VERSION
if (-not $Version) { $Version = 'latest' }

$BaseUrl = $env:PXS_RELEASE_BASE_URL
$Token = $env:GITHUB_TOKEN
if (-not $Token) { $Token = $env:GH_TOKEN }

$Tag = $null
if ($Version -ne 'latest') {
    if ($Version.StartsWith('v')) { $Tag = $Version } else { $Tag = "v$Version" }
}

$archValue = $env:PROCESSOR_ARCHITEW6432
if (-not $archValue) { $archValue = $env:PROCESSOR_ARCHITECTURE }
switch -Regex (($archValue + '').ToUpperInvariant()) {
    'ARM64' { $Arch = 'arm64'; break }
    'AMD64|EM64T|X64' { $Arch = 'amd64'; break }
    default { throw "Unsupported CPU architecture: $archValue" }
}

$InstallDir = $env:PXS_INSTALL_DIR
if (-not $InstallDir) {
    if (-not $env:LOCALAPPDATA) { throw 'LOCALAPPDATA is not set; set PXS_INSTALL_DIR instead.' }
    $InstallDir = Join-Path $env:LOCALAPPDATA 'pxs\bin'
}

$TempDir = Join-Path ([IO.Path]::GetTempPath()) ('pxs-install-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null

function Save-PublicFile {
    param(
        [Parameter(Mandatory=$true)][string]$Url,
        [Parameter(Mandatory=$true)][string]$OutFile
    )
    try {
        $null = Invoke-WebRequest -UseBasicParsing -Uri $Url -OutFile $OutFile
    } catch {
        throw "Failed downloading $Url. If $Repo is private, set GITHUB_TOKEN or GH_TOKEN, or authenticate the gh CLI."
    }
}

function Save-ApiFile {
    param(
        [Parameter(Mandatory=$true)][string]$Url,
        [Parameter(Mandatory=$true)][string]$OutFile
    )
    $headers = @{
        Authorization = "Bearer $Token"
        Accept = 'application/octet-stream'
        'User-Agent' = 'pxs-installer'
    }
    try {
        $null = Invoke-WebRequest -UseBasicParsing -Uri $Url -Headers $headers -OutFile $OutFile
    } catch {
        throw "Failed downloading a release asset through the GitHub API. Check that the token can read releases for $Repo."
    }
}

function Get-ChecksumEntry {
    param(
        [Parameter(Mandatory=$true)][string]$ChecksumPath,
        [Parameter(Mandatory=$true)][string]$Arch
    )
    $suffix = "_windows_$Arch.zip"
    $entry = Get-Content $ChecksumPath | ForEach-Object {
        $fields = $_.Trim() -split '\s+'
        if ($fields.Count -ge 2) {
            [pscustomobject]@{ Hash = $fields[0]; Name = $fields[1] }
        }
    } | Where-Object {
        $_.Name.StartsWith('pxs_') -and $_.Name.EndsWith($suffix)
    } | Select-Object -First 1

    if (-not $entry) {
        throw "Could not locate a Windows/$Arch release archive in checksums.txt"
    }
    return $entry
}

function Resolve-ApiRelease {
    if ($Version -eq 'latest') {
        $releaseUri = "https://api.github.com/repos/$Repo/releases/latest"
    } else {
        $releaseUri = "https://api.github.com/repos/$Repo/releases/tags/$Tag"
    }

    $headers = @{
        Authorization = "Bearer $Token"
        Accept = 'application/vnd.github+json'
        'User-Agent' = 'pxs-installer'
    }
    try {
        $response = Invoke-RestMethod -Uri $releaseUri -Headers $headers
        return $response
    } catch {
        throw "Failed resolving release $Version for $Repo through the GitHub API. Check GITHUB_TOKEN/GH_TOKEN and the token's repository access."
    }
}

function Save-WithApi {
    param([Parameter(Mandatory=$true)][string]$TempDir)

    $release = Resolve-ApiRelease
    $checksumAsset = $release.assets | Where-Object { $_.name -eq 'checksums.txt' } | Select-Object -First 1
    if (-not $checksumAsset) { throw "Release $Version does not contain checksums.txt" }

    $checksumPath = Join-Path $TempDir 'checksums.txt'
    Save-ApiFile -Url $checksumAsset.url -OutFile $checksumPath

    $entry = Get-ChecksumEntry -ChecksumPath $checksumPath -Arch $Arch
    $archiveAsset = $release.assets | Where-Object { $_.name -eq $entry.Name } | Select-Object -First 1
    if (-not $archiveAsset) { throw "Release $Version does not contain $($entry.Name)" }

    $archivePath = Join-Path $TempDir $entry.Name
    Save-ApiFile -Url $archiveAsset.url -OutFile $archivePath
    return @{
        Entry = $entry
        ArchivePath = $archivePath
    }
}

function Test-GhAuth {
    if (-not (Get-Command gh -ErrorAction SilentlyContinue)) { return $false }
    & gh auth status *> $null
    return ($LASTEXITCODE -eq 0)
}

function Save-GhAsset {
    param(
        [Parameter(Mandatory=$true)][string]$ReleaseTag,
        [Parameter(Mandatory=$true)][string]$AssetName,
        [Parameter(Mandatory=$true)][string]$TempDir
    )
    & gh release download $ReleaseTag --repo $Repo --pattern $AssetName --dir $TempDir --clobber | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "Failed downloading $AssetName from release $ReleaseTag with gh."
    }
}

function Save-WithGh {
    param([Parameter(Mandatory=$true)][string]$TempDir)

    $releaseTag = $Tag
    if ($Version -eq 'latest') {
        $releaseTag = (& gh release view --repo $Repo --json tagName --jq .tagName 2>$null)
        if ($LASTEXITCODE -ne 0 -or -not $releaseTag) {
            throw "Failed resolving the latest release for $Repo with gh."
        }
        $releaseTag = $releaseTag.Trim()
    }

    Save-GhAsset -ReleaseTag $releaseTag -AssetName 'checksums.txt' -TempDir $TempDir
    $checksumPath = Join-Path $TempDir 'checksums.txt'
    $entry = Get-ChecksumEntry -ChecksumPath $checksumPath -Arch $Arch
    Save-GhAsset -ReleaseTag $releaseTag -AssetName $entry.Name -TempDir $TempDir

    return @{
        Entry = $entry
        ArchivePath = (Join-Path $TempDir $entry.Name)
    }
}

function Save-WithBaseUrl {
    param(
        [Parameter(Mandatory=$true)][string]$Base,
        [Parameter(Mandatory=$true)][string]$TempDir
    )

    $trimmedBase = $Base.TrimEnd('/')
    $checksumPath = Join-Path $TempDir 'checksums.txt'
    Save-PublicFile -Url "$trimmedBase/checksums.txt" -OutFile $checksumPath

    $entry = Get-ChecksumEntry -ChecksumPath $checksumPath -Arch $Arch
    $archivePath = Join-Path $TempDir $entry.Name
    Save-PublicFile -Url "$trimmedBase/$($entry.Name)" -OutFile $archivePath

    return @{
        Entry = $entry
        ArchivePath = $archivePath
    }
}

try {
    if ($BaseUrl) {
        $download = Save-WithBaseUrl -Base $BaseUrl -TempDir $TempDir
    } elseif ($Token) {
        $download = Save-WithApi -TempDir $TempDir
    } elseif (Test-GhAuth) {
        $download = Save-WithGh -TempDir $TempDir
    } else {
        if ($Version -eq 'latest') {
            $publicBase = "https://github.com/$Repo/releases/latest/download"
        } else {
            $publicBase = "https://github.com/$Repo/releases/download/$Tag"
        }
        $download = Save-WithBaseUrl -Base $publicBase -TempDir $TempDir
    }

    $actualHash = (Get-FileHash -Algorithm SHA256 -Path $download.ArchivePath).Hash.ToLowerInvariant()
    $expectedHash = $download.Entry.Hash.ToLowerInvariant()
    if ($actualHash -ne $expectedHash) {
        throw "Checksum verification failed for $($download.Entry.Name)"
    }

    $extractDir = Join-Path $TempDir 'extract'
    New-Item -ItemType Directory -Path $extractDir -Force | Out-Null
    Expand-Archive -Path $download.ArchivePath -DestinationPath $extractDir -Force

    $binary = Get-ChildItem -Path $extractDir -Recurse -Filter 'pxs.exe' | Select-Object -First 1
    if (-not $binary) {
        throw "Archive $($download.Entry.Name) did not contain pxs.exe"
    }

    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    $destination = Join-Path $InstallDir 'pxs.exe'
    Copy-Item -Path $binary.FullName -Destination $destination -Force

    $userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
    $pathParts = @()
    if ($userPath) { $pathParts = $userPath -split ';' | Where-Object { $_ } }
    if ($pathParts -notcontains $InstallDir) {
        if ($userPath) {
            $newUserPath = $userPath.TrimEnd(';') + ';' + $InstallDir
        } else {
            $newUserPath = $InstallDir
        }
        [Environment]::SetEnvironmentVariable('Path', $newUserPath, 'User')
    }

    $sessionPathParts = @()
    if ($env:Path) { $sessionPathParts = $env:Path -split ';' | Where-Object { $_ } }
    if ($sessionPathParts -notcontains $InstallDir) {
        $env:Path = $InstallDir + ';' + $env:Path
    }

    Write-Host "Installed pxs to $destination"
    & $destination version
    Write-Host 'If a new terminal does not find pxs, restart the terminal so the updated user PATH is loaded.'
} finally {
    Remove-Item -Path $TempDir -Recurse -Force -ErrorAction SilentlyContinue
}
