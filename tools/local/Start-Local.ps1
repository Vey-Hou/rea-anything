$ErrorActionPreference = 'Stop'
$settingsRoot = if (Test-Path (Join-Path $PSScriptRoot 'local.env')) { $PSScriptRoot } else { 'D:\Local project artifacts\rea-anything' }
$envFile = Join-Path $settingsRoot 'local.env'
if (-not (Test-Path $envFile)) { throw 'Copy local.env.example to local.env and set DEEPSEEK_API_KEY.' }
$settings = Get-Content $envFile | ConvertFrom-StringData
$env:WSL_UTF8 = '1'
$keepalivePath = Join-Path $settingsRoot 'wsl-keepalive.json'
$keepalive = $null
if (Test-Path $keepalivePath) {
    $saved = Get-Content $keepalivePath -Raw | ConvertFrom-Json
    $keepalive = Get-Process -Id $saved.processId -ErrorAction SilentlyContinue
    if ($keepalive -and $keepalive.StartTime.ToUniversalTime().Ticks.ToString() -ne $saved.startedTicks) { $keepalive = $null }
}
if (-not $keepalive) {
    $keepalive = Start-Process -FilePath "$env:WINDIR\System32\wsl.exe" -ArgumentList @('-d','REA-Docker','-u','root','--exec','sleep','infinity') -WindowStyle Hidden -PassThru
    @{ processId=$keepalive.Id; startedTicks=$keepalive.StartTime.ToUniversalTime().Ticks.ToString() } | ConvertTo-Json | Set-Content $keepalivePath -Encoding utf8
}
& wsl.exe -d REA-Docker -u root --exec systemctl start docker
if ($LASTEXITCODE -ne 0) { throw 'Docker Engine startup failed.' }
$compose = @('-d','REA-Docker','-u','root','--exec','docker','compose','--project-directory','/mnt/d/Github lib/rea-anything','--env-file','/mnt/d/Local project artifacts/rea-anything/local.env','-f','/mnt/d/Local project artifacts/rea-anything/compose.local.yaml')
if ([string]::IsNullOrWhiteSpace($settings.DEEPSEEK_API_KEY)) {
    & wsl.exe @compose stop worker
    if ($LASTEXITCODE -ne 0) { throw 'Analysis worker shutdown failed.' }
    & wsl.exe @compose up -d api web edge
} else {
    & wsl.exe @compose up -d
}
if ($LASTEXITCODE -ne 0) { throw 'Application startup failed.' }
$site = $settings.REA_SITE_URL.TrimEnd('/')
for ($attempt = 0; $attempt -lt 10; $attempt++) {
    try {
        foreach ($address in @($site, ($site + '/api/queue'))) {
            $response = Invoke-WebRequest -Uri $address -NoProxy -TimeoutSec 3
            if ($response.StatusCode -ne 200) { throw "Service returned HTTP $($response.StatusCode)" }
        }
        break
    } catch {
        if ($attempt -eq 9) { throw "Services started but the webpage or API is unreachable. Check the REA-Docker network. $($_.Exception.Message)" }
        Start-Sleep -Milliseconds 500
    }
}

& wsl.exe @compose ps
Write-Output "Application: $($settings.REA_SITE_URL)"
if ([string]::IsNullOrWhiteSpace($settings.DEEPSEEK_API_KEY)) { Write-Output 'Analysis worker is stopped until DEEPSEEK_API_KEY is configured.' }
