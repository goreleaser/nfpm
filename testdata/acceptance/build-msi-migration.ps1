# Builds the per-user migration packages: "old" with the last nFPM that used file
# key paths, "new" with this tree. arm64 is only built, for native validation.
$ErrorActionPreference = 'Stop'

$oldNfpm = 'github.com/goreleaser/nfpm/v2/cmd/nfpm@145586e71eb471213f7c98801f0deddf0c71a1a4'

foreach ($number in 0..109) {
    $folder = './dist/migrate-tree/d{0:d3}/sub' -f $number
    New-Item -ItemType Directory -Force $folder | Out-Null
    Set-Content (Join-Path $folder 'a.conf') $number
}

function Build-Package([string]$nfpm, [string]$version, [string]$arch, [string]$payload, [string]$name) {
    $env:MSI_VERSION = $version
    $env:MSI_ARCH = $arch
    $env:MSI_PAYLOAD = $payload
    go run $nfpm pkg -f ./testdata/acceptance/msi.user-migrate.yaml -p msi -t "./dist/migrate-$name.msi"
    if ($LASTEXITCODE -ne 0) { throw "Building migrate-$name failed" }
}

foreach ($arch in @('amd64', '386')) {
    foreach ($payload in @(@{ Name = 'old'; Message = 'nfpm-msix-test-ok' }, @{ Name = 'new'; Message = 'nfpm-msi-v2-test-ok' })) {
        $env:GOARCH = $arch
        go build "-ldflags=-X=main.message=$($payload.Message)" -o "./dist/migrate-$($payload.Name)-$arch.exe" ./testdata/acceptance/testapp/
        $code = $LASTEXITCODE
        Remove-Item Env:GOARCH
        if ($code -ne 0) { throw "Building the $arch payload failed" }
    }
    Build-Package $oldNfpm '1.0.0' $arch "./dist/migrate-old-$arch.exe" "old-$arch"
    Build-Package './cmd/nfpm' '2.0.0' $arch "./dist/migrate-new-$arch.exe" "new-$arch"
}
Build-Package './cmd/nfpm' '2.0.0' 'arm64' './dist/migrate-new-amd64.exe' 'new-arm64'
