# Installs UniLB on Windows, for the current user (no administrator needed).
#
#   irm https://github.com/guy-uy/unilb/releases/latest/download/install.ps1 | iex
#
# Run it again to upgrade. The download is checked against the release's
# checksums before anything is installed. To change something, set these
# first, e.g. $env:UNILB_VERSION = "0.1.0":
#
#   UNILB_VERSION        this version instead of the latest
#   UNILB_INSTALL_DIR    where it goes (default: %LOCALAPPDATA%\Programs\unilb)
#   UNILB_NO_PATH        set to 1 to leave your PATH alone
#   UNILB_DOWNLOAD_URL   a mirror instead of the release page
#
# To remove it, delete that folder.
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue' # the progress bar makes downloads crawl in PowerShell 5
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $repo = 'https://github.com/guy-uy/unilb'

    # The machine's real architecture, even from a 32-bit or emulated PowerShell.
    $machine = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    $arch = switch ($machine) {
        'AMD64' { 'amd64' }
        'ARM64' { 'arm64' }
        default { throw "No UniLB build for $machine" }
    }

    $version = "$env:UNILB_VERSION".TrimStart('v')
    if (-not $version) {
        # The "latest" page redirects to the newest tag.
        $request = [Net.WebRequest]::Create("$repo/releases/latest")
        $request.AllowAutoRedirect = $false
        $response = $request.GetResponse()
        $location = $response.Headers['Location']
        $response.Close()
        if ($location -notmatch '/tag/v(.+)$') { throw "Can't find the latest release: see $repo/releases" }
        $version = $Matches[1]
    }
    $base = if ($env:UNILB_DOWNLOAD_URL) { $env:UNILB_DOWNLOAD_URL } else { "$repo/releases/download/v$version" }
    $dir = if ($env:UNILB_INSTALL_DIR) { $env:UNILB_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\unilb' }
    $file = "unilb_${version}_windows_$arch.zip"

    $tmp = Join-Path ([IO.Path]::GetTempPath()) "unilb-$([Guid]::NewGuid())"
    New-Item -ItemType Directory $tmp | Out-Null
    try {
        Write-Host "Downloading UniLB $version (windows_$arch)..."
        Invoke-WebRequest -UseBasicParsing "$base/$file" -OutFile "$tmp\$file"
        Invoke-WebRequest -UseBasicParsing "$base/checksums.txt" -OutFile "$tmp\checksums.txt"
        $want = Get-Content "$tmp\checksums.txt" | ForEach-Object { $sum, $name = $_ -split '\s+', 2; if ($name -eq $file) { $sum } }
        if (-not $want) { throw "$file isn't in checksums.txt: not installing" }
        if ((Get-FileHash "$tmp\$file" -Algorithm SHA256).Hash -ne $want) { throw "$file doesn't match its checksum: not installing" }

        Expand-Archive "$tmp\$file" "$tmp\unpacked"
        New-Item -ItemType Directory -Force $dir | Out-Null
        $exe = Join-Path $dir 'unilb.exe'
        # Windows can't overwrite a running program, but it can rename it.
        $old = "$exe.old"
        if (Test-Path $old) { Remove-Item $old -Force -ErrorAction SilentlyContinue }
        if (Test-Path $exe) { Move-Item $exe $old -Force }
        Copy-Item "$tmp\unpacked\unilb.exe" $exe
        if (Test-Path $old) { Remove-Item $old -Force -ErrorAction SilentlyContinue }
        Write-Host "Installed $exe ($(& $exe -version))"
    }
    finally {
        Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }

    if ($env:UNILB_NO_PATH -ne '1') {
        $path = [Environment]::GetEnvironmentVariable('Path', 'User')
        if (($path -split ';') -notcontains $dir) {
            [Environment]::SetEnvironmentVariable('Path', ("$path".TrimEnd(';') + ";$dir").TrimStart(';'), 'User')
            Write-Host "Added $dir to your PATH (new terminals will see it)."
        }
        if (($env:Path -split ';') -notcontains $dir) { $env:Path += ";$dir" }
    }
    Write-Host 'Try it:  unilb -demo'
}
