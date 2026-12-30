<#
.SYNOPSIS
  Prepara a máquina de desenvolvimento do whatsapp-gateway (Windows, sem Docker).

.DESCRIPTION
  Pode rodar quantas vezes quiser: só instala o que falta e nunca sobrescreve um .env ou launch.json que já existe.

  1. instala Go, Git, VS Code e ffmpeg pelo winget, se faltarem;
  2. instala o depurador do Go (dlv) e as extensões do VS Code;
  3. cria o .env a partir do .env.example;
  4. baixa as dependências e compila gateway, voz e simulador;
  5. confere o .env, a rede até o 10.4.4.24 e as portas.

.EXAMPLE
  .\scripts\instalar-dev.ps1
  .\scripts\instalar-dev.ps1 -PastaPortal C:\projetos\portal   # cria também o F5 do portal
  .\scripts\instalar-dev.ps1 -SoConferir                       # não instala nem cria nada
#>
param(
    [string] $PastaPortal = '',
    [switch] $SoConferir
)

$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$Raiz = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
Set-Location $Raiz
$script:pendencias = @()

function Write-Etapa([string] $t) { Write-Host "`n==> $t" -ForegroundColor Cyan }
function Write-Bom([string] $t) { Write-Host "  ok       $t" -ForegroundColor Green }
function Write-Falta([string] $t) { Write-Host "  PENDENTE $t" -ForegroundColor Yellow; $script:pendencias += $t }

# O PATH desta janela não muda sozinho depois de um winget install.
function Update-Caminho {
    $env:Path = [Environment]::GetEnvironmentVariable('Path', 'Machine') + ';' + [Environment]::GetEnvironmentVariable('Path', 'User') + ';' + (Join-Path $env:USERPROFILE 'go\bin')
}
function Test-Programa([string] $nome) { return [bool](Get-Command $nome -ErrorAction SilentlyContinue) }

# Exe que escreve em stderr não pode derrubar o script no PowerShell 5.1: quem decide é o código de saída.
function Invoke-Exe([scriptblock] $bloco) {
    $antes = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { & $bloco 2>&1 | ForEach-Object { "$_" } | Out-Host } finally { $ErrorActionPreference = $antes }
    return $LASTEXITCODE
}

function Install-Programa([string] $comando, [string] $id, [string] $nome) {
    if (Test-Programa $comando) { Write-Bom $nome; return }
    if ($SoConferir) { Write-Falta "$nome não está instalado"; return }
    if (-not (Test-Programa 'winget')) { Write-Falta "$nome não está instalado, e esta máquina não tem winget: instale à mão"; return }
    Write-Host "  instalando $nome..."
    [void](Invoke-Exe { winget install --id $id --exact --source winget --accept-package-agreements --accept-source-agreements })
    Update-Caminho
    if (Test-Programa $comando) { Write-Bom $nome } else { Write-Falta "$nome não foi encontrado depois de instalar: feche e abra o terminal e rode de novo" }
}

Update-Caminho

Write-Etapa 'Programas'
Install-Programa 'git' 'Git.Git' 'Git'
Install-Programa 'go' 'GoLang.Go' 'Go'
Install-Programa 'code' 'Microsoft.VisualStudioCode' 'VS Code'
Install-Programa 'ffmpeg' 'Gyan.FFmpeg' 'ffmpeg (só para gravação de ligação)'
$temGo = Test-Programa 'go'

Write-Etapa 'Depurador e extensões do VS Code'
if (Test-Programa 'dlv') { Write-Bom 'dlv' }
elseif ($SoConferir -or -not $temGo) { Write-Falta 'dlv (depurador do Go) não está instalado' }
elseif ((Invoke-Exe { go install github.com/go-delve/delve/cmd/dlv@latest }) -eq 0) { Write-Bom 'dlv' }
else { Write-Falta 'dlv não instalou; veja o erro acima' }

if (Test-Programa 'code') {
    $extensoes = @(code --list-extensions)
    foreach ($e in 'golang.go', 'xdebug.php-debug') {
        if ($extensoes -contains $e) { Write-Bom $e }
        elseif ($SoConferir) { Write-Falta "extensão $e não está instalada" }
        elseif ((Invoke-Exe { code --install-extension $e }) -eq 0) { Write-Bom $e }
        else { Write-Falta "extensão $e não instalou" }
    }
}

Write-Etapa 'Arquivo .env'
$valores = @{}
if (-not (Test-Path '.env') -and -not $SoConferir) {
    Copy-Item '.env.example' '.env'
    Write-Host '  .env criado a partir do .env.example'
}
if (Test-Path '.env') {
    foreach ($linha in Get-Content '.env' -Encoding UTF8) {
        if ($linha -match '^\s*([A-Z0-9_]+)\s*=\s*(.*?)\s*$') { $valores[$Matches[1]] = $Matches[2] }
    }
    # só o nome da variável vai para a tela, nunca o valor.
    $vazias = @($valores.Keys | Where-Object { $valores[$_] -match 'PREENCHER' } | Sort-Object)
    if ($vazias.Count) { Write-Falta "preencha no .env: $($vazias -join ', ')" } else { Write-Bom '.env preenchido' }
    if ($valores['DATABASE_URL'] -match '10\.4\.4\.30') { Write-Falta 'DATABASE_URL aponta para o 10.4.4.30, que é PRODUÇÃO: troque para 10.4.4.24 antes de subir' }
    if (-not $valores['ZAPI_BASE_URL']) { Write-Falta 'ZAPI_BASE_URL vazia: sem ela o simulador não funciona (use http://localhost:8092)' }
    foreach ($k in 'ZAPI_INSTANCE_ID', 'ZAPI_INSTANCE_TOKEN', 'ZAPI_CLIENT_TOKEN') {
        if ($valores[$k]) { Write-Falta "$k está preenchida: deixe vazia fora da produção" }
    }
} else { Write-Falta 'não existe .env na raiz' }

Write-Etapa 'Compilar'
if ($temGo) {
    if ((Invoke-Exe { go mod download }) -ne 0) { Write-Falta 'go mod download falhou; veja o erro acima' }
    elseif ((Invoke-Exe { go build ./... }) -ne 0) { Write-Falta 'a compilação falhou; veja o erro acima' }
    else { Write-Bom 'gateway, voz e simulador compilam' }
} else { Write-Falta 'sem Go não dá para compilar' }

Write-Etapa 'Rede e portas'
$cliente = New-Object Net.Sockets.TcpClient
try {
    if ($cliente.ConnectAsync('10.4.4.24', 5432).Wait(4000)) { Write-Bom 'banco de homologação 10.4.4.24:5432 responde' }
    else { Write-Falta '10.4.4.24:5432 não respondeu: confira a rede ou a VPN' }
} catch { Write-Falta '10.4.4.24:5432 recusou a conexão: confira a rede ou a VPN' } finally { $cliente.Dispose() }
$emUso = @(Get-NetTCPConnection -State Listen -ErrorAction SilentlyContinue)
foreach ($p in @(@(8090, 'gateway'), @(8091, 'voz'), @(8092, 'simulador'))) {
    $dono = $emUso | Where-Object LocalPort -eq $p[0] | Select-Object -First 1
    if (-not $dono) { Write-Bom "porta $($p[0]) livre ($($p[1]))"; continue }
    $nome = (Get-Process -Id $dono.OwningProcess -ErrorAction SilentlyContinue).ProcessName
    Write-Falta "porta $($p[0]) ($($p[1])) já está em uso por $nome"
}

if ($PastaPortal) {
    Write-Etapa 'F5 do portal'
    $destino = Join-Path $PastaPortal '.vscode\launch.json'
    if (-not (Test-Path (Join-Path $PastaPortal 'spark'))) { Write-Falta "$PastaPortal não parece ser o portal (não tem o arquivo spark)" }
    elseif (Test-Path $destino) { Write-Bom 'o portal já tem .vscode\launch.json; não mexi nele' }
    elseif ($SoConferir) { Write-Falta 'o portal não tem .vscode\launch.json' }
    else {
        New-Item -ItemType Directory -Force (Split-Path $destino) | Out-Null
        Copy-Item (Join-Path $PSScriptRoot 'portal-launch.json') $destino
        Write-Bom 'criado .vscode\launch.json no portal'
    }
    if (-not (Test-Programa 'php')) { Write-Falta 'php não está no PATH' }
    elseif (@(php -m) -contains 'xdebug') { Write-Bom 'php com xdebug' }
    else { Write-Falta 'o php do PATH está sem xdebug: ative no php.ini' }
}

Write-Host ''
if ($script:pendencias.Count) {
    Write-Host "Faltam $($script:pendencias.Count) item(ns):" -ForegroundColor Yellow
    $script:pendencias | ForEach-Object { Write-Host "  - $_" -ForegroundColor Yellow }
    exit 1
}
Write-Host 'Tudo pronto. Abra a pasta no VS Code (code .) e aperte F5.' -ForegroundColor Green
