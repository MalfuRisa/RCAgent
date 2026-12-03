[CmdletBinding()]
param(
    [switch] $CheckLocal,
    [switch] $CheckModel,
    [switch] $AliTokenPlan,
    [string] $Run
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
$beijing = [DateTimeOffset]::UtcNow.ToOffset([TimeSpan]::FromHours(8))
$batch = '{0}-{1}' -f $beijing.ToString('yyyyMMdd-HHmmss'),[Guid]::NewGuid().ToString('N').Substring(0, 8)
$relativeArchive = "var/prd50-intranet/$batch"
$archive = Join-Path $repo $relativeArchive
[System.IO.Directory]::CreateDirectory($archive) | Out-Null
Write-Host "本次归档 $archive"

$code = 1
$bootstrapReason = ''
try {
    if ($CheckLocal -and $CheckModel) { throw '两个本机检查选项不能同时使用' }
    $manifestFile = Join-Path $PSScriptRoot 'intranet_acceptance/manifest.json'
    $manifest = Get-Content -LiteralPath $manifestFile -Raw -Encoding UTF8 | ConvertFrom-Json
    $wsl = Get-Command wsl.exe -ErrorAction Stop
    $invokeArgs = @('-d', $manifest.distro, '--cd', $repo, '--exec', $manifest.python,
                    '-B', '-u', '-m', 'local_testing.intranet_acceptance', $relativeArchive)
    if ($CheckLocal) { $invokeArgs += '--check-local' }
    if ($CheckModel) { $invokeArgs += '--check-model' }
    if ($AliTokenPlan) { $invokeArgs += '--ali-token-plan' }
    if ($Run) { $invokeArgs += @('--run', $Run) }
    & $wsl.Source @invokeArgs
    $code = $LASTEXITCODE
    if ($code -ne 0) {
        $bootstrapReason = "WSL/Python 入口退出码 $code。请核对本机 KylinUbuntu、Python 3.13 和已备依赖。"
    }
} catch {
    $bootstrapReason = $_.Exception.Message
} finally {
    $summary = Join-Path $archive 'summary.json'
    if (-not (Test-Path -LiteralPath $summary -PathType Leaf)) {
        $record = [ordered]@{
            status = 'blocked'
            stage = 'windows_wsl_bootstrap'
            reason = $bootstrapReason
            exit_code = $code
            archive = $archive
            started_at = $beijing.ToString('o')
        }
        [System.IO.File]::WriteAllText($summary, ($record | ConvertTo-Json), [System.Text.UTF8Encoding]::new($false))
        Write-Host "入口阻塞 $bootstrapReason"
    }
    Write-Host "最终归档 $archive"
}
exit $code
