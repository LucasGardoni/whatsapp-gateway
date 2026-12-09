<#
.SYNOPSIS
  Publica o whatsapp-gateway na appsmre01 (10.4.4.34, Docker).

.DESCRIPTION
  1. go vet + go test (pule com -PularTestes);
  2. compila gateway e goose para Linux (CGO_ENABLED=0);
  3. monta o pacote em bin\releases-linux\<versao> (binários, migrations, Dockerfile, compose, atualizar.sh);
  4. envia por scp para /tmp/wg-<versao> no servidor;
  5. roda "sudo sh atualizar.sh" no servidor (pede a senha do SSH e do sudo; nada de senha neste script).

  Enquanto não existir /opt/whatsapp-gateway/LIBERADO no servidor, o passo 5 só prepara a imagem: o container
  e as migrations não são tocados (o gateway de produção ainda é o NSSM do .32).

  O SSH da appsmre01 só aceita 10.4.4.205 e 10.4.4.32: rodar de uma dessas máquinas ou liberar a de origem no UFW.

.EXAMPLE
  .\scripts\publicar-linux.ps1
  .\scripts\publicar-linux.ps1 -SoEnviar      # só envia o pacote e mostra o comando do servidor
  .\scripts\publicar-linux.ps1 -SoMontar      # só monta o pacote local (sem SSH)
#>
param(
    [string] $Servidor = '10.4.4.34',
    [string] $Usuario = 'lider',
    [switch] $PularTestes,
    [switch] $SoMontar,
    [switch] $SoEnviar
)

$ErrorActionPreference = 'Stop'
# A saída do servidor vem em UTF-8; sem isto o PS 5.1 mostra "n├úo" no lugar de "não".
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$GooseVersao = 'v3.27.3'
$Raiz = Resolve-Path (Join-Path $PSScriptRoot '..')
Set-Location $Raiz

function Executar([string] $descricao, [scriptblock] $bloco) {
    Write-Host "==> $descricao" -ForegroundColor Cyan
    # PS 5.1: stderr de exe com Stop vira erro fatal mesmo com código 0; quem decide é o $LASTEXITCODE.
    $antes = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $bloco 2>&1 | ForEach-Object { "$_" } } finally { $ErrorActionPreference = $antes }
    if ($LASTEXITCODE -ne 0) { throw "$descricao falhou (código $LASTEXITCODE)" }
}

$sha = (git rev-parse --short HEAD).Trim()
$sujo = if (git status --porcelain) { '-sujo' } else { '' }
$versao = '{0}-{1}{2}' -f (Get-Date -Format 'yyyyMMdd-HHmm'), $sha, $sujo
$pacote = Join-Path $Raiz "bin\releases-linux\$versao"
Write-Host "Versão: $versao"

if (-not $PularTestes) {
    Executar 'go vet' { go vet ./... }
    Executar 'go test' { go test ./... }
}

New-Item -ItemType Directory -Force $pacote | Out-Null
$envAntes = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED; GOBIN = $env:GOBIN }
try {
    $env:GOOS = 'linux'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
    Executar 'compilar gateway (linux/amd64)' { go build -trimpath -ldflags '-s -w' -o (Join-Path $pacote 'gateway') ./cmd/gateway }

    # go install não aceita -o com GOOS diferente; compila num módulo temporário.
    $tmpGoose = Join-Path $env:TEMP "goose-build-$GooseVersao"
    if (-not (Test-Path (Join-Path $tmpGoose 'goose'))) {
        New-Item -ItemType Directory -Force $tmpGoose | Out-Null
        Push-Location $tmpGoose
        try {
            if (-not (Test-Path 'go.mod')) { Executar 'goose: go mod init' { go mod init goosebuild } }
            Executar "goose: baixar $GooseVersao" { go get "github.com/pressly/goose/v3/cmd/goose@$GooseVersao" }
            $tags = 'no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb'
            Executar 'compilar goose (linux/amd64, só postgres)' { go build -trimpath -ldflags '-s -w' -tags $tags -o goose github.com/pressly/goose/v3/cmd/goose }
        } finally { Pop-Location }
    }
    Copy-Item (Join-Path $tmpGoose 'goose') (Join-Path $pacote 'goose') -Force
} finally {
    foreach ($k in $envAntes.Keys) { Set-Item "env:$k" -Value $envAntes[$k] -ErrorAction SilentlyContinue; if ($null -eq $envAntes[$k]) { Remove-Item "env:$k" -ErrorAction SilentlyContinue } }
}

Copy-Item (Join-Path $Raiz 'migrations') (Join-Path $pacote 'migrations') -Recurse -Force
foreach ($arq in 'Dockerfile', 'docker-compose.yml', 'atualizar.sh') {
    # Grava com LF: o checkout com autocrlf pode ter trazido CRLF.
    $texto = [IO.File]::ReadAllText((Join-Path $Raiz "deploy\linux\$arq")) -replace "`r`n", "`n"
    [IO.File]::WriteAllText((Join-Path $pacote $arq), $texto, (New-Object Text.UTF8Encoding $false))
}
Write-Host "Pacote: $pacote" -ForegroundColor Green
if ($SoMontar) { return }

$destino = "/tmp/wg-$versao"
Executar "enviar para $Servidor" { scp -q -r $pacote "${Usuario}@${Servidor}:$destino" }

$remoto = "sudo sh $destino/atualizar.sh $versao $destino && rm -rf $destino"
if ($SoEnviar) {
    Write-Host "Pacote enviado. No servidor:" -ForegroundColor Yellow
    Write-Host "  ssh -t ${Usuario}@${Servidor} `"$remoto`""
    return
}

$logDir = Join-Path $Raiz 'bin\deploy-logs'
New-Item -ItemType Directory -Force $logDir | Out-Null
$log = Join-Path $logDir "linux-$versao.log"
Write-Host "==> atualizar no servidor (log: $log)" -ForegroundColor Cyan
$ErrorActionPreference = 'Continue'
ssh -t "${Usuario}@${Servidor}" $remoto 2>&1 | ForEach-Object { "$_" } | Tee-Object -FilePath $log
$ErrorActionPreference = 'Stop'
if ($LASTEXITCODE -ne 0) { throw "deploy no servidor falhou (código $LASTEXITCODE); ver $log" }
Write-Host "Publicado: $versao" -ForegroundColor Green
