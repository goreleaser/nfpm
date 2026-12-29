# Installs a per-user package with a nested install_dir over folders that already
# exist, as after a roaming profile download, and checks which ones its uninstall
# removes. A redirected install does not use the default vendor folder, so that
# one must survive. Upgrades and uninstalls recover the redirect by themselves.
param([Parameter(Mandatory)][string]$Fixture)
$ErrorActionPreference = 'Stop'

function Invoke-Installer([string]$operation, [string]$name, [string]$label, [string]$properties = '') {
    $arguments = "$operation `"$(Join-Path $Fixture "$name.msi")`" /qn /norestart $properties /L*V `"$(Join-Path $Fixture "$label.log")`""
    $process = Start-Process msiexec.exe -ArgumentList $arguments -Wait -PassThru
    if ($process.ExitCode -ne 0) { throw "$label returned $($process.ExitCode)" }
}

$vendor = Join-Path $env:LOCALAPPDATA 'Programs\NfpmMsiVendor'
if (Test-Path $vendor) { throw "$vendor already exists" }
foreach ($redirected in @($false, $true)) {
    foreach ($upgraded in @($false, $true)) {
        $label = "user-nested-redirected-$redirected-upgraded-$upgraded"
        $redirect = Join-Path $env:TEMP ('nfpm nested ' + [guid]::NewGuid().ToString('N'))
        $target = Join-Path $vendor 'Suite\NfpmMsiNested'
        $properties = ''
        if ($redirected) {
            $target = Join-Path $redirect 'Product'
            $properties = "INSTALLFOLDER=`"$target`""
        }
        $cleanup = ''
        try {
            New-Item -ItemType Directory -Force $vendor, (Join-Path $target 'tools\bin') | Out-Null
            Invoke-Installer '/i' 'foo-user-nested' "$label-install" $properties
            $cleanup = 'foo-user-nested'
            if ($upgraded) {
                Invoke-Installer '/i' 'foo-user-nested-new' "$label-upgrade"
                $cleanup = 'foo-user-nested-new'
            }
            if (-not (Test-Path (Join-Path $target 'tools\bin\app.exe'))) { throw "$label did not install into $target" }
            if ($redirected -and (Get-ChildItem $vendor -Force)) { throw "$label used the default vendor folder" }
            Invoke-Installer '/x' $cleanup "$label-remove"
            $cleanup = ''
            if (Test-Path $target) { throw "$label left the install folder behind" }
            if ($redirected -and -not (Test-Path $vendor)) { throw "$label removed the unused default vendor folder" }
            if (-not $redirected -and (Test-Path $vendor)) { throw "$label left the default vendor folder behind" }
            Write-Host "NESTED_INSTALL_FOLDER_CLEANUP_OK redirected=$redirected upgraded=$upgraded"
        } finally {
            if ($cleanup) { Invoke-Installer '/x' $cleanup "$label-cleanup" }
            Remove-Item $vendor, $redirect -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
}
