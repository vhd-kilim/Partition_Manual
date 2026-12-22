# Guia de Verificação para IAs e Auditores Técnicos

Este documento fornece um checklist determinístico e comandos copiáveis para que qualquer IA ou revisor técnico valide a integridade, a compilação, a segurança e os invariantes do repositório `github.com/vhd-kilim/Partition_Manual`.

## 1. Verificações de Build, Formatação e Testes

Execute na raiz do repositório (Go 1.24, zero dependências externas):

```bash
# 1. Garantir ausência de dependências externas no go.mod
cat go.mod

# 2. Formatação Go
test -z "$(gofmt -l .)"

# 3. Análise estática no host e cross-check para Windows
go vet ./...
GOOS=windows GOARCH=amd64 go vet ./...

# 4. Testes unitários, de propriedade aleatória, layout de structs Win32 e crash/recovery com race detector
go test -race -count=1 ./...

# 5. Cross-build do executável Windows e build nativo Linux
mkdir -p dist
GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/PartitionManual.exe ./cmd/partition-manual
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/partition-manual ./cmd/partition-manual
```

Critérios de aprovação:
- `go.mod` não possui bloco `require`.
- `gofmt -l .` retorna vazio.
- `go vet` e `go test -race` retornam exit code `0`.
- Ambos os binários compilam sem erros.

## 2. Ciclo E2E Real com Imagem GPT de 64 MiB

Este fluxo testa criação de GPT real, sondagem de filesystems, planejamento com partição bloqueadora (`WinRE`), verificação SHA-256, recusa de hash incorreto, execução real com journal e re-inspeção pós-commit sem tocar discos físicos:

```bash
set -euo pipefail
WORKDIR="$(mktemp -d)"
BIN="./dist/partition-manual"
IMG="${WORKDIR}/dualboot.img"
PLAN="${WORKDIR}/plan.json"
JOURNAL="${WORKDIR}/dualboot.img.journal.json"

# 1. Criar imagem GPT real de 64 MiB (Windows 11 + WinRE + Ubuntu ext4 + Swap)
go run ./tools/mkimage -scenario dualboot-win11-ubuntu -out "$IMG"

# 2. Inspecionar tabela GPT antes da mudança (IDs lidos da tabela são p1..p6)
"$BIN" inspect --image "$IMG" --json > "${WORKDIR}/before.json"
grep -q '"table_type": "gpt"' "${WORKDIR}/before.json"

# 3. Planejar transferência de 6 MiB de Windows 11 (p3) para Ubuntu (p5) atravessando WinRE (p4)
"$BIN" plan transfer \
  --image "$IMG" \
  --source p3 \
  --target p5 \
  --amount-mb 6 \
  --allow-system=true \
  --out "$PLAN"
grep -q '"reorganization_required": true' "$PLAN"
grep -q '"verified": true' "$PLAN"

# 4. Verificar formalmente as 8 invariantes + SHA-256
"$BIN" verify --plan "$PLAN"

# 5. Confirmar que hash inválido é rejeitado (deve retornar exit code != 0)
if "$BIN" apply --plan "$PLAN" --image "$IMG" --confirm-hash "0000" 2>/dev/null; then
  echo "FALHA: apply deveria rejeitar hash inválido"
  exit 1
fi

# 6. Aplicar com o hash SHA-256 exato
PLAN_HASH="$(grep -oE '"plan_hash": "[0-9a-f]{64}"' "$PLAN" | head -n1 | cut -d'"' -f4)"
"$BIN" apply \
  --plan "$PLAN" \
  --image "$IMG" \
  --journal "$JOURNAL" \
  --confirm-hash "$PLAN_HASH" > "${WORKDIR}/apply.json"
grep -q '"completed": true' "${WORKDIR}/apply.json"
test -f "$JOURNAL"

# 7. Re-inspecionar imagem modificada e validar tabela GPT íntegra
"$BIN" inspect --image "$IMG"

# 8. Testar compactação + realinhamento 4Kn (alinhamento 1 MiB)
IMG4K="${WORKDIR}/frag4kn.img"
PLAN4K="${WORKDIR}/compact4kn.json"
go run ./tools/mkimage -scenario fragmented-nvme-4kn -out "$IMG4K"
"$BIN" plan compact --image "$IMG4K" --realign=true --out "$PLAN4K"
"$BIN" verify --plan "$PLAN4K"

# E2E Modo Pré-OS (Windows ativo à direita do Linux -> offline_preos_required)
IMG_PREOS="${WORKDIR}/win_right.img"
PLAN_PREOS="${WORKDIR}/win_right.plan.json"
go run ./tools/mkimage -scenario win-right-of-linux -out "$IMG_PREOS"
"$BIN" plan transfer --image "$IMG_PREOS" --source p3 --target p2 --amount-mb 8 --out "$PLAN_PREOS"
"$BIN" preos-run --plan "$PLAN_PREOS" --image "$IMG_PREOS" --no-countdown --no-reboot

rm -rf "$WORKDIR"
```

## 3. Auditoria de API Local e Schema `/api/audit`

Ao iniciar o servidor em modo headless sobre uma imagem de teste (fora do Windows não há discos físicos; o modo fica `unsupported`):

```bash
go run ./tools/mkimage -scenario dualboot-win11-ubuntu -out /tmp/dualboot.img
./dist/partition-manual gui --image /tmp/dualboot.img --no-browser --port 0
```

O servidor imprime na saída padrão:

```text
Partition Manual v1.3.0-beta.1 iniciado.
URL: http://127.0.0.1:<PORTA>/?token=<TOKEN_HEX_64>
```

Para consultar `GET /api/audit` ou `GET /api/preos/status` (autenticados por `X-Session-Token` ou `Authorization: Bearer`):

```bash
curl -fsS \
  -H "X-Session-Token: <TOKEN_HEX_64>" \
  "http://127.0.0.1:<PORTA>/api/audit"
```

### Schema JSON de `GET /api/audit`

```json
{
  "schema_version": "1.0",
  "generated_at": "2026-12-19T23:00:00Z",
  "mode": "image",
  "environment": {
    "os": "linux",
    "arch": "amd64",
    "is_admin": false,
    "windows_supported": false,
    "version": "1.3.0-beta.1",
    "image_path": "/tmp/dualboot.img"
  },
  "disk": {
    "id": "image:dualboot.img",
    "table_type": "gpt",
    "logical_sector_size": 512,
    "physical_sector_size": 4096,
    "partitions": [],
    "gaps": []
  },
  "spacing_diagnosis": {
    "direct_allocation_blocked": false,
    "blocking_reasons": [],
    "blocking_partition_ids": [],
    "fragmented_gap_count": 0,
    "total_unallocated_bytes": 0,
    "largest_contiguous_gap_bytes": 0,
    "misaligned_partition_ids": [],
    "reorganization_required": false
  },
  "ssd_health": {
    "is_ssd": true,
    "media_type": "nvme_ssd",
    "bus_type": "nvme",
    "trim_supported": true,
    "logical_sector_size": 512,
    "physical_sector_size": 4096,
    "align_target_bytes": 1048576,
    "misaligned_partitions": []
  },
  "active_plan": null,
  "summary_notes": []
}
```

Endpoints principais protegidos por token (`X-Session-Token` ou `Authorization: Bearer`):
- `GET /api/status`
- `GET /api/disks`
- `POST /api/elevate`
- `POST /api/physical/reload`
- `POST /api/plan/transfer`
- `POST /api/plan/resize`
- `POST /api/plan/compact`
- `POST /api/plan/move`
- `POST /api/plan/verify`
- `POST /api/apply`
- `GET /api/jobs/{id}/events` (SSE; aceita também `?token=`)
- `GET /api/audit`

### Checagens negativas de segurança no servidor

- Requisição a `/api/audit` **sem token** deve retornar `HTTP 401`.
- Requisição com cabeçalho `Origin: https://evil.example` deve retornar `HTTP 403`.
- Requisição com cabeçalho `Host: example.com` deve retornar `HTTP 403`.

## 4. Lista de Invariantes Obrigatórias (`planner.VerifyPlan`)

Todo plano aprovado (`plan.Verified == true`) deve satisfazer todas as 8 verificações:

| Código | Invariante | O que garante |
| :--- | :--- | :--- |
| `NO_OVERLAP` | Ausência de Sobreposição | Em nenhum passo intermediário ou final duas partições ocupam o mesmo setor LBA. |
| `IN_BOUNDS` | Limites Utilizáveis | Toda partição permanece estritamente dentro de `[FirstUsableLBA, LastUsableLBA]`. |
| `COPY_DIRECTION` | Direção de Cópia Segura | Movimentos para a esquerda usam `forward`; movimentos para a direita com auto-sobreposição usam `backward`. |
| `MIN_SIZE` | Tamanho Mínimo Seguro | Nenhuma partição é reduzida abaixo de `MinSizeBytes` (ou da margem segura calculada sobre `UsedBytes`). |
| `SSD_ALIGNMENT` | Alinhamento SSD 1 MiB | Toda partição movida ou redimensionada respeita `Disk.AlignSectors()` (1 MiB e setor físico). |
| `EXACT_POST_STATE` | Estado Final Exato | Simular todas as operações a partir de `BeforeDisk` produz exatamente `AfterDisk`. |
| `TRIM_SAFETY` | Segurança de TRIM/UNMAP | Faixas TRIM só existem para SSDs com TRIM habilitado, dentro dos limites utilizáveis e disjuntas de todas as partições finais. |
| `ORDER_PRESERVED` | Ordem Relativa Preservada | A ordem das partições de topo não é alterada e partições lógicas MBR permanecem intactas. |

## 5. Verificações Específicas de Código (Auditoria Rápida)

- **Offsets ABI Windows x64:** Confirmar que `internal/win32/ioctl_layout_test.go` passa (`IOCTL_*`, `FSCTL_*` e layouts de structs).
- **GPT/MBR & fallback de backup:** Confirmar que `internal/table/gpt_mbr_test.go` e `internal/table/probe_test.go` passam em 512B e 4096B.
- **Crash & Resume por journal:** Confirmar que `TestCrashAndResumeFromJournal` em `internal/engine/executor_test.go` injeta `ErrInjectedCrash`, retoma do journal e valida integridade SHA-256 bit a bit de todas as partições.
- **Adulteração de plano:** Confirmar que `TestVerifyPlan_DetectsTampering` e `verify --plan` detectam qualquer alteração em `plan.json`.
- **Plano aplicado = plano revisado:** Confirmar que `TestApplyRealImageAndSSEStream` em `internal/server/server_test.go` aplica por `plan_id` + `plan_hash` e preserva os atributos GPT de 64 bits da WinRE (`0x8000000000000001`), que o JavaScript arredondaria.
- **Sem simulação nem WSL:** não existe `internal/win32/wsl_windows.go`, e as rotas `/api/scenarios/load` e `/api/image/open` respondem 404 (coberto por `TestNoSimulationMode`).
