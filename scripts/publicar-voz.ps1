<#
.SYNOPSIS
  Publica o servidor de voz na appsmre01 (10.4.4.34, Docker, /opt/voz).

.DESCRIPTION
  1. go vet + go test do pacote da voz (pule com -PularTestes);
  2. compila o binário para Linux (CGO_ENABLED=0) com o nome "voz";
  3. monta o pacote em bin\releases-voz\<versao> (binário, Dockerfile, compose, atualizar.sh);
  4. envia por scp para /tmp/voz-<versao> no servidor;
  5. roda "sudo sh atualizar.sh" no servidor (pede a senha do SSH e do sudo).

  Desde a fase 2 o binário vem de ./cmd/voz (servidor de chamadas). Ele usa o banco do gateway: a migration
  00039_voz.sql sobe com o deploy do gateway (publicar-linux.ps1), que precisa vir antes.

  O SSH da appsmre01 só aceita 10.4.4.205 e 10.4.4.32: rodar de uma dessas máquinas ou liberar a de origem no UFW.

.EXAMPLE
  .\scripts\publicar-voz.ps1
  .\scripts\publicar-voz.ps1 -SoMontar      # só monta o pacote local (sem SSH)
  .\scripts\publicar-voz.ps1 -SoEnviar      # só envia e mostra o comando do servidor
#>
param(
    [string] $Servidor = '10.4.4.34',
    [string] $Usuario = 'lider',
    [string] $Comando = './cmd/voz',
    [switch] $PularTestes,
    [switch] $SoMontar,
    [switch] $SoEnviar
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$Raiz = Resolve-Path (Join-Path $PSScriptRoot '..')
Set-Location $Raiz

function Executar([string] $descricao, [scriptblock] $bloco) {
    Write-Host "==> $descricao" -ForegroundColor Cyan
    $antes = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $bloco 2>&1 | ForEach-Object { "$_" } } finally { $ErrorActionPreference = $antes }
    if ($LASTEXITCODE -ne 0) { throw "$descricao falhou (código $LASTEXITCODE)" }
}

$sha = (git rev-parse --short HEAD).Trim()
$sujo = if (git status --porcelain) { '-sujo' } else { '' }
$versao = '{0}-{1}{2}' -f (Get-Date -Format 'yyyyMMdd-HHmm'), $sha, $sujo
$pacote = Join-Path $Raiz "bin\releases-voz\$versao"
Write-Host "Versão: $versao ($Comando)"

if (-not $PularTestes) {
    Executar 'go vet' { go vet $Comando ./internal/voz/... }
    Executar 'go test' { go test ./internal/voz/... }
}

New-Item -ItemType Directory -Force $pacote | Out-Null
$envAntes = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED }
try {
    $env:GOOS = 'linux'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
    Executar 'compilar voz (linux/amd64)' { go build -trimpath -ldflags '-s -w' -o (Join-Path $pacote 'voz') $Comando }
} finally {
    foreach ($k in $envAntes.Keys) { if ($null -eq $envAntes[$k]) { Remove-Item "env:$k" -ErrorAction SilentlyContinue } else { Set-Item "env:$k" -Value $envAntes[$k] } }
}

foreach ($arq in 'Dockerfile', 'docker-compose.yml', 'atualizar.sh') {
    # Grava com LF: o checkout com autocrlf pode ter trazido CRLF.
    $texto = [IO.File]::ReadAllText((Join-Path $Raiz "deploy\voz\$arq")) -replace "`r`n", "`n"
    [IO.File]::WriteAllText((Join-Path $pacote $arq), $texto, (New-Object Text.UTF8Encoding $false))
}
Write-Host "Pacote: $pacote" -ForegroundColor Green
if ($SoMontar) { return }

$destino = "/tmp/voz-$versao"
Executar "enviar para $Servidor" { scp -q -r $pacote "${Usuario}@${Servidor}:$destino" }

$remoto = "sudo sh $destino/atualizar.sh $versao $destino && rm -rf $destino"
if ($SoEnviar) {
    Write-Host "Pacote enviado. No servidor:" -ForegroundColor Yellow
    Write-Host "  ssh -t ${Usuario}@${Servidor} `"$remoto`""
    return
}

$logDir = Join-Path $Raiz 'bin\deploy-logs'
New-Item -ItemType Directory -Force $logDir | Out-Null
$log = Join-Path $logDir "voz-$versao.log"
Write-Host "==> atualizar no servidor (log: $log)" -ForegroundColor Cyan
$ErrorActionPreference = 'Continue'
ssh -t "${Usuario}@${Servidor}" $remoto 2>&1 | ForEach-Object { "$_" } | Tee-Object -FilePath $log
$ErrorActionPreference = 'Stop'
if ($LASTEXITCODE -ne 0) { throw "deploy no servidor falhou (código $LASTEXITCODE); ver $log" }
Write-Host "Publicado: $versao" -ForegroundColor Green
