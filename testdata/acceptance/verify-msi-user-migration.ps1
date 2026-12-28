# Run by verify-msi-user.ps1 as a standard user: upgrade packages with file key
# paths to packages with HKCU key paths, then repair and uninstall them.
param([Parameter(Mandatory)][string]$Fixture)
$ErrorActionPreference = 'Stop'

$upgradeCode = '{6C0D3A1E-2F4B-4C8D-9E71-5A0B8D2C4F16}'
$longName = ('[' * 65) + '.exe'
# Windows PowerShell reads this script in the ANSI code page: spell the emoji out
$wideName = ('[' * 45) + ([char]::ConvertFromUtf32(0x1F600) * 30) + '.exe'
$installer = New-Object -ComObject WindowsInstaller.Installer
# unlike WScript.Shell, it returns characters outside the ANSI code page
$shell = New-Object -ComObject Shell.Application
$startShortcut = Join-Path $env:APPDATA 'Microsoft\Windows\Start Menu\Programs\NfpmMigrate.lnk'
$desktopShortcut = Join-Path $env:USERPROFILE 'Desktop\NfpmMigrateLong.lnk'
$wideShortcut = Join-Path $env:USERPROFILE 'Desktop\NfpmMigrateWide.lnk'
$classKey = 'HKCU:\Software\Classes\.nfpmmigrate'
$productKey = 'HKCU:\Software\NfpmMsiMigrate'

function Invoke-Installer([string]$operation, [string]$name, [string]$step, [string]$properties = '') {
    $package = Join-Path $Fixture "migrate-$name.msi"
    $log = Join-Path $Fixture "migrate-$name-$step.log"
    $arguments = "$operation `"$package`" $properties /qn /norestart /L*V `"$log`""
    $process = Start-Process msiexec.exe -ArgumentList $arguments -Wait -PassThru
    if ($process.ExitCode -ne 0) { throw "$step of $name returned $($process.ExitCode)" }
}

function Get-Product {
    $products = @($installer.RelatedProducts($upgradeCode))
    if ($products.Count -ne 1) { throw "Expected one product, found $($products.Count)" }
    return $products[0]
}

function Assert-Installed([string]$target) {
    $executable = Join-Path $target 'testapp.exe'
    if ((& $executable).Trim() -ne 'nfpm-msi-v2-test-ok') { throw 'Wrong payload after the upgrade' }
    foreach ($case in @(
        @{ Link = $startShortcut; File = $executable },
        @{ Link = $desktopShortcut; File = (Join-Path $target "long\$longName") },
        @{ Link = $wideShortcut; File = (Join-Path $target "wide\$wideName") }
    )) {
        if (-not (Test-Path -LiteralPath $case.File)) { throw "$($case.File) is missing" }
        $folder = $shell.Namespace((Split-Path $case.Link))
        $resolved = $folder.ParseName((Split-Path $case.Link -Leaf)).GetLink.Path
        if ($resolved -ne $case.File) { throw "$($case.Link) points at '$resolved', not '$($case.File)'" }
    }
    if ((Get-ItemProperty $productKey).Installed -ne '1') { throw 'HKCU value is missing' }
    if ((Get-ItemProperty -LiteralPath $classKey).Marker -ne '1') { throw 'HKCR value is missing' }
}

# The registry values the package owns, each in the view of its component. All
# are under HKCU (root 1, or -1 which is HKCU for a per-user install).
function Get-OwnedValues([string]$package) {
    $database = $installer.OpenDatabase($package, 0)
    $query = 'SELECT `Registry`.`Root`, `Registry`.`Key`, `Registry`.`Name`, `Registry`.`Component_`, `Component`.`Attributes` ' +
        'FROM `Registry`, `Component` WHERE `Registry`.`Component_` = `Component`.`Component`'
    $view = $database.OpenView($query)
    # these calls emit $null, which must not become values
    $null = $view.Execute()
    while ($record = $view.Fetch()) {
        if ($record.StringData(1) -notin @('1', '-1')) { throw "Registry value outside HKCU: $($record.StringData(2))" }
        $bits = 'Registry32'
        if ([int]$record.StringData(5) -band 0x100) { $bits = 'Registry64' }
        [pscustomobject]@{ Key = $record.StringData(2); Name = $record.StringData(3); Component = $record.StringData(4); View = $bits }
    }
    $null = $view.Close()
}

function Test-Value($value) {
    $base = [Microsoft.Win32.RegistryKey]::OpenBaseKey('CurrentUser', $value.View)
    $key = $base.OpenSubKey($value.Key)
    $found = $null -ne $key -and $null -ne $key.GetValue($value.Name)
    if ($key) { $key.Close() }
    $base.Close()
    return $found
}

foreach ($arch in @('amd64', '386')) {
    $target = Join-Path $env:LOCALAPPDATA "nfpm migrate $arch"
    Invoke-Installer '/i' "old-$arch" 'install' "INSTALLFOLDER=`"$target`""
    $oldProduct = Get-Product
    # the saved folder is used again: it is not repeated
    Invoke-Installer '/i' "new-$arch" 'upgrade'
    $product = Get-Product
    if ($product -eq $oldProduct) { throw 'The major upgrade kept the old ProductCode' }
    Assert-Installed $target
    if (Test-Path (Join-Path $env:LOCALAPPDATA 'Programs\NfpmMsiMigrate')) { throw 'The upgrade used the default folder' }

    $database = $installer.OpenDatabase((Join-Path $Fixture "migrate-new-$arch.msi"), 0)
    $view = $database.OpenView('SELECT `ComponentId` FROM `Component`')
    $view.Execute()
    $components = 0
    while ($record = $view.Fetch()) {
        $keyPath = $installer.ComponentPath($product, $record.StringData(1))
        # 01: is HKCU, 21: its 64-bit view
        if ($keyPath -notmatch '^[02]1:') { throw "Component is registered at '$keyPath', not under HKCU" }
        $components++
    }
    $view.Close()
    if ($components -lt 110) { throw "Only $components components were checked" }

    Remove-Item (Join-Path $target 'testapp.exe')
    Invoke-Installer '/fa' "new-$arch" 'repair'
    Assert-Installed $target

    $owned = @(Get-OwnedValues (Join-Path $Fixture "migrate-new-$arch.msi"))
    # one value per file component, the install location and the two of the package
    if ($owned.Count -lt 115 -or $owned.Component -notcontains 'NfpmInstallLocation') {
        throw "Only $($owned.Count) owned registry values found"
    }
    foreach ($value in $owned) {
        if (-not (Test-Value $value)) { throw "$($value.Key)\$($value.Name) is missing before uninstall" }
    }

    $kept = Join-Path $target 'many\d007\sub\user.txt'
    Set-Content $kept 'mine'
    Invoke-Installer '/x' "new-$arch" 'remove'
    if (@($installer.RelatedProducts($upgradeCode)).Count -ne 0) { throw 'The product remains registered' }
    foreach ($path in @($startShortcut, $desktopShortcut, $wideShortcut, $classKey)) {
        if (Test-Path -LiteralPath $path) { throw "$path remains after uninstall" }
    }
    foreach ($value in $owned) {
        if (Test-Value $value) { throw "$($value.Key)\$($value.Name) remains after uninstall" }
    }
    # only the file of the user and the folders leading to it are left
    $left = @(Get-ChildItem $target -Recurse -Force | ForEach-Object { $_.FullName.Substring($target.Length + 1) } | Sort-Object)
    $expected = @('many', 'many\d007', 'many\d007\sub', 'many\d007\sub\user.txt')
    if (($left -join ';') -ne ($expected -join ';')) { throw "Left after uninstall: $($left -join ', ')" }
    Remove-Item $target -Recurse
    Write-Host "STANDARD_USER_MIGRATION_OK arch=$arch"
}
