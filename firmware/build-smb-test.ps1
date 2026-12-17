$ErrorActionPreference = 'Stop'
Push-Location $PSScriptRoot
try {
    $env:GOTOOLCHAIN = 'local'
    $env:GOOS = 'linux'
    $env:GOARCH = 'arm'
    $env:GOARM = '7'
    $env:CGO_ENABLED = '0'
    & go build -trimpath -o .\nd-v26bx-smb-test .
    if ($LASTEXITCODE) { throw 'Linux ARMv7 SMB test build failed' }
    (Get-FileHash -Algorithm SHA256 .\nd-v26bx-smb-test).Hash.ToLowerInvariant() | Set-Content .\nd-v26bx-smb-test.sha256
    Get-Item .\nd-v26bx-smb-test | Select-Object Name,Length
} finally {
    Pop-Location
}
