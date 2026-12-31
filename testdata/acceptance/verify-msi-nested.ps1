# Installs a per-user package with a nested install_dir over folders that already
# exist, as after a roaming profile download, and checks which ones its uninstall
# removes. Redirecting the install folder leaves its default parents in place, so
# only the ones the install still uses may go. Upgrades and uninstalls recover the
# redirect by themselves.
param([Parameter(Mandatory)][string]$Fixture)
$ErrorActionPreference = 'Stop'

function Invoke-Installer([string]$operation, [string]$name, [string]$label, [string]$properties = '') {
    $arguments = "$operation `"$(Join-Path $Fixture "$name.msi")`" /qn /norestart $properties /L*V `"$(Join-Path $Fixture "$label.log")`""
    $process = Start-Process msiexec.exe -ArgumentList $arguments -Wait -PassThru
    if ($process.ExitCode -ne 0) { throw "$label returned $($process.ExitCode)" }
}

$vendor = Join-Path $env:LOCALAPPDATA 'Programs\NfpmMsiVendor'
if (Test-Path $vendor) { throw "$vendor already exists" }
$outside = Join-Path $env:TEMP ('nfpm nested ' + [guid]::NewGuid().ToString('N'))
# Unused is the topmost existing default folder that the install does not use.
$cases = @(
    @{ Name = 'default'; Target = "$vendor\Suite\NfpmMsiNested"; Unused = '' }
    @{ Name = 'outside-vendor'; Target = "$outside\Product"; Unused = $vendor }
    @{ Name = 'inside-vendor'; Target = "$vendor\Alternate"; Unused = '' }
    @{ Name = 'inside-vendor-beside-suite'; Target = "$vendor\Alternate"; Unused = "$vendor\Suite" }
)
foreach ($case in $cases) {
    foreach ($upgraded in @($false, $true)) {
        $label = "user-nested-$($case.Name)-upgraded-$upgraded"
        $target = $case.Target
        $properties = ''
        if ($case.Name -ne 'default') { $properties = "INSTALLFOLDER=`"$target`"" }
        $cleanup = ''
        try {
            New-Item -ItemType Directory -Force $vendor, (Join-Path $target 'tools\bin') | Out-Null
            if ($case.Unused) { New-Item -ItemType Directory -Force $case.Unused | Out-Null }
            Invoke-Installer '/i' 'foo-user-nested' "$label-install" $properties
            $cleanup = 'foo-user-nested'
            if ($upgraded) {
                Invoke-Installer '/i' 'foo-user-nested-new' "$label-upgrade"
                $cleanup = 'foo-user-nested-new'
            }
            if (-not (Test-Path (Join-Path $target 'tools\bin\app.exe'))) { throw "$label did not install into $target" }
            if ($case.Unused -and (Get-ChildItem $case.Unused -Force)) { throw "$label used $($case.Unused)" }
            Invoke-Installer '/x' $cleanup "$label-remove"
            $cleanup = ''
            if (Test-Path $target) { throw "$label left the install folder behind" }
            if ($case.Unused -and -not (Test-Path $case.Unused)) { throw "$label removed the unused folder $($case.Unused)" }
            if (-not $case.Unused -and (Test-Path $vendor)) { throw "$label left the default vendor folder behind" }
            Write-Host "NESTED_INSTALL_FOLDER_CLEANUP_OK case=$($case.Name) upgraded=$upgraded"
        } finally {
            if ($cleanup) { Invoke-Installer '/x' $cleanup "$label-cleanup" }
            Remove-Item $vendor, $outside -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
}
