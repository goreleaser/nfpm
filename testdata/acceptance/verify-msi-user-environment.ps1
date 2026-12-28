# Run by verify-msi-user.ps1 as a standard user: the variables of a per-user
# package are written on install and repair, replaced by a major upgrade and
# removed on uninstall, leaving what was there before and the machine untouched.
param([Parameter(Mandatory)][string]$Fixture)
$ErrorActionPreference = 'Stop'

$names = @('Path', 'NFPM_MSI_SET', 'NFPM_MSI_APPEND', 'NFPM_MSI_PREPEND')

function Get-Entries([string]$name, [string]$scope) {
    $value = [Environment]::GetEnvironmentVariable($name, $scope)
    # Windows Installer may drop a trailing separator: compare the entries
    return (@("$value" -split ';' | Where-Object { $_ }) -join ';')
}

function Invoke-Installer([string]$name, [string]$operation, [string]$step) {
    $package = Join-Path $Fixture "$name.msi"
    $log = Join-Path $Fixture "$name-$step.log"
    $process = Start-Process msiexec.exe -ArgumentList "$operation `"$package`" /qn /norestart /L*V `"$log`"" -Wait -PassThru
    if ($process.ExitCode -ne 0) { throw "$step of $name returned $($process.ExitCode)" }
}

function Assert-Machine {
    foreach ($name in $names) {
        if ((Get-Entries $name 'Machine') -ne $machine[$name]) { throw "The machine variable $name changed" }
    }
}

function Assert-User([hashtable]$expected) {
    foreach ($name in $names) {
        $actual = Get-Entries $name 'User'
        if ($actual -ne $expected[$name]) { throw "$name is '$actual', expected '$($expected[$name])'" }
    }
    Assert-Machine
}

$machine = @{}
foreach ($name in $names) { $machine[$name] = Get-Entries $name 'Machine' }
foreach ($name in @('NFPM_MSI_APPEND', 'NFPM_MSI_PREPEND')) {
    [Environment]::SetEnvironmentVariable($name, 'kept', 'User')
}
$before = @{ Path = (Get-Entries 'Path' 'User'); NFPM_MSI_SET = ''; NFPM_MSI_APPEND = 'kept'; NFPM_MSI_PREPEND = 'kept' }
$folder = (Join-Path $env:LOCALAPPDATA 'Programs\NfpmMsiEnvironment') + '\'
$installed = @{
    Path = (@($before.Path, $folder) | Where-Object { $_ }) -join ';'
    NFPM_MSI_SET = 'old'
    NFPM_MSI_APPEND = 'kept;added'
    NFPM_MSI_PREPEND = 'added;kept'
}

Invoke-Installer 'environment-user-old' '/i' 'install'
Assert-User $installed

[Environment]::SetEnvironmentVariable('NFPM_MSI_SET', $null, 'User')
Invoke-Installer 'environment-user-old' '/fa' 'repair'
Assert-User $installed

Invoke-Installer 'environment-user-new' '/i' 'upgrade'
$installed.NFPM_MSI_SET = 'new'
Assert-User $installed

Invoke-Installer 'environment-user-new' '/x' 'remove'
Assert-User $before
foreach ($name in @('NFPM_MSI_APPEND', 'NFPM_MSI_PREPEND')) {
    [Environment]::SetEnvironmentVariable($name, $null, 'User')
}
Write-Host 'STANDARD_USER_ENVIRONMENT_INSTALL_REPAIR_UPGRADE_REMOVE_OK'
