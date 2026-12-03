[CmdletBinding()]
param(
    [switch] $AliTokenPlan,
    [switch] $CheckLocal,
    [ValidateSet('prd53','prd56')]
    [string] $Suite = 'prd53'
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
$beijing = [DateTimeOffset]::UtcNow.ToOffset([TimeSpan]::FromHours(8))
$name = '{0}-{1}' -f $beijing.ToString('yyyyMMdd-HHmmss'),[Guid]::NewGuid().ToString('N').Substring(0, 8)
$archiveArgument = "var/$Suite-intranet/$name"
$archive = Join-Path $repo $archiveArgument
[IO.Directory]::CreateDirectory($archive) | Out-Null
Write-Host "$($Suite.ToUpperInvariant()) 归档 $archive"
if (-not $CheckLocal) { Write-Host '正式模型使用 Aliyun Token Plan deepseek-v4.1-flash（1017）' }

$exitCode = 1
$reason = ''
try {
    $manifestPath = Join-Path $PSScriptRoot 'intranet_acceptance/manifest.json'
    $manifest = Get-Content -LiteralPath $manifestPath -Raw -Encoding UTF8 | ConvertFrom-Json
    $wsl = Get-Command wsl.exe -ErrorAction Stop
    $probeOptions = @{
        FilePath = $wsl.Source
        ArgumentList = @('-d', $manifest.distro, '-u', 'root', '--exec', $manifest.python, '--version')
        PassThru = $true
        WindowStyle = 'Hidden'
        RedirectStandardOutput = Join-Path $archive 'wsl-probe.stdout.log'
        RedirectStandardError = Join-Path $archive 'wsl-probe.stderr.log'
    }
    $probe = Start-Process @probeOptions
    try {
        if (-not $probe.WaitForExit(25000)) {
            if (-not $probe.HasExited) { $probe.Kill() }
            throw "25 秒内未收到 $($manifest.distro) 的 Python 版本。请确认 WSL 可启动后重试。"
        }
        if ($probe.ExitCode -ne 0) {
            throw "$($manifest.distro) 无法启动已备 Python（退出码 $($probe.ExitCode)）。详见 wsl-probe.stderr.log。"
        }
    } finally {
        $probe.Dispose()
    }
    $argsList = @('-d', $manifest.distro, '-u', 'root', '--cd', $repo, '--exec', $manifest.python,
                  '-B', '-u', '-m', 'local_testing.multiturn_acceptance', $archiveArgument)
    if ($CheckLocal) { $argsList += '--check-local' }
    if ($Suite -eq 'prd56') { $argsList += @('--suite', 'prd56') }
    & $wsl.Source @argsList
    $exitCode = $LASTEXITCODE
    if ($exitCode -ne 0) { $reason = "WSL 联调入口退出码 $exitCode。请查看本批归档。" }
} catch {
    $reason = $_.Exception.Message
} finally {
    $summary = Join-Path $archive 'summary.json'
    if (-not (Test-Path -LiteralPath $summary -PathType Leaf)) {
        $record = [ordered]@{
            status = 'blocked'
            stage = 'windows_wsl_bootstrap'
            reason = $reason
            exit_code = $exitCode
            archive = $archive
            started_at = $beijing.ToString('o')
            check_local = [bool]$CheckLocal
        }
        [IO.File]::WriteAllText($summary, ($record | ConvertTo-Json), [Text.UTF8Encoding]::new($false))
        Write-Host "入口阻塞 $reason"
    }
    Write-Host "最终归档 $archive"
}
exit $exitCode
