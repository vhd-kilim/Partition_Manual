# Arquitetura do Partition Manual

Este documento descreve a organização modular, os algoritmos centrais, o formato de tabelas/journal, a camada Win32 e o modelo de segurança do **Partition Manual**. O módulo (`github.com/vhd-kilim/Partition_Manual`) usa **Go 1.24 puro**, sem dependências externas.

## Diagrama de Pacotes

```mermaid
flowchart TD
    CLI["cmd/partition-manual<br/>(CLI, GUI launcher, app.manifest)"]
    SRV["internal/server<br/>(HTTP loopback, token, Origin, UI embutida, SSE)"]
    PREOS["internal/preos<br/>(WinRE RAM-disk, BCD one-shot, runner offline)"]
    PLAN["internal/planner<br/>(Diagnóstico, DP O(n²), Agendador, Verificador SHA-256)"]
    ENG["internal/engine<br/>(Executor, Copier overlap-safe, Journal, FileDevice)"]
    TBL["internal/table<br/>(GPT dual-CRC32, MBR/EBR, ProbeFilesystem)"]
    WIN["internal/win32<br/>(IOCTL/FSCTL, UAC, extent lookup, stubs não-Windows)"]
    MOD["internal/model<br/>(Tipos de domínio, alinhamento, gaps)"]

    CLI --> SRV
    CLI --> PREOS
    CLI --> PLAN
    CLI --> ENG
    CLI --> TBL
    CLI --> WIN
    CLI --> MOD

    SRV --> PREOS
    SRV --> PLAN
    SRV --> ENG
    SRV --> TBL
    SRV --> WIN
    SRV --> MOD

    PREOS --> PLAN
    PREOS --> ENG
    PREOS --> WIN
    PREOS --> MOD

    ENG --> PLAN
    ENG --> TBL
    ENG --> MOD

    WIN --> ENG
    WIN --> TBL
    WIN --> MOD

    PLAN --> MOD
    TBL --> MOD
```

| Pacote | Responsabilidade |
| :--- | :--- |
| `internal/model` | Estruturas imutáveis/serializáveis (`Disk`, `Partition`, `Gap`, `Operation`, `Plan`, `SpacingDiagnosis`, `ProgressEvent`), cálculo de alinhamento (`AlignSectors`, `ComputeAlignment`) e recomputação de lacunas (`RecomputeGaps`). |
| `internal/table` | Leitura e escrita binária de **GPT** (com GUIDs mixed-endian, ordem atômica backup→primário e CRC32 duplo) e **MBR/EBR** (com guarda contra ciclos), além de `ProbeFilesystem` (LUKS, BitLocker, NTFS, ReFS, exFAT, FAT32, XFS, ext2/3/4, Linux Swap, Btrfs) com janelas alinhadas a 4 KiB. |
| `internal/planner` | Diagnóstico de fragmentação/bloqueio (`DiagnoseDisk`), planejamento mínimo em TBW (`PlanTransfer`, `PlanResize`, `PlanCompact`, `PlanMove`) e verificador formal independente (`VerifyPlan`). |
| `internal/engine` | Interface `BlockDevice`/`VolumeController`, `FileDevice` estritamente alinhado a setor, cópia segura contra sobreposição (`OverlapSafeCopy`), atualização do `HiddenSectors` no BPB NTFS (`UpdateNTFSHiddenSectors`), journal atômico (`SaveJournalAtomic`, `CaptureTableBackup`, `RestoreTableBackup`), `PreflightCheck` e executor (`ExecutePlan`, `ResumeFromJournal`). |
| `internal/preos` | Modo Pré-OS (estilo AOMEI) usando o próprio `Winre.wim` do Windows em RAM-disk: checagem de pré-requisitos (BitLocker, espaço livre, arquitetura 64-bit, UEFI/BIOS), injeção via `DISM` + `winpeshl.ini`, agendamento único `bcdedit /bootsequence`, execução offline com identificação do disco por `DiskGUID`/`MBRSignature`, deleção do WIM temporário antes da movimentação, reparo condicional de boot (`bcdboot`) e retorno de `result.json` ao Windows. |
| `internal/ntfsmove` | Lê a MFT, descobre quem ocupa o final de um volume NTFS e decide para onde cada pedaço vai antes da redução. Independente de plataforma e testado com volumes simulados. |
| `internal/win32` | Implementação nativa Windows (`//go:build windows`) para enumeração e I/O físico (`\\.\PhysicalDriveN`), detecção de SSD/TRIM/alinhamento/firmware (`GetFirmwareType`), resolução de volumes por extent exato com retry PnP (`FindVolumeRootForExtent`, `FindDiskByIdentity`), lock/dismount, NTFS shrink/extend e elevação UAC (`ShellExecuteW "runas"`). Off-Windows usa `provider_stub.go`. |
| `internal/server` | Servidor HTTP local em `127.0.0.1` com UI web embutida (`//go:embed ui/*`), armazenamento server-side de planos (`plan_id` + `plan_hash`), endpoints `/api/preos/*`, SSE para progresso em tempo real, endpoint de auditoria (`/api/audit`) e proteção por loopback/Origin/token. |
| `internal/disktools` | Operações diretas na tabela e no conteúdo, independentes de plataforma: criar/apagar/inicializar, MBR→GPT (o MBR é gravado por último), busca de partições perdidas e clonagem com conferência. Toda escrita confere antes que o disco continua como foi mostrado. |
| `internal/usage` | Mede pastas e arquivos em paralelo, sem seguir links. |
| `internal/update` | Procura versões no GitHub, baixa o instalador e confere o SHA-256. |
| `internal/appwindow` | Janela Win32 com WebView2, sem DLL nem dependência externa. |
| `cmd/partition-manual` | Ponto de entrada CLI (`gui`, `inspect`, `plan`, `verify`, `apply`, `recover`, `preos`, `preos-run`, `version`, `help`), abertura da janela do programa (ou, sem WebView2, `Edge --app` / `Chrome --app`), ícone e `app.manifest`. |

## Planejador por Programação Dinâmica ($O(n^2)$)

O núcleo de otimização (`solveMinBytesMoved` em `internal/planner/planner.go`) escolhe posições iniciais alinhadas `targets[i]` para cada partição de topo $i \in \{0, \dots, n-1\}$ preservando a ordem relativa, respeitando os limites utilizáveis `[FirstUsableLBA, LastUsableLBA]`, o alinhamento ótimo (`Disk.AlignSectors()`, tipicamente `1 MiB` e ao menos um setor físico completo) e as restrições de imobilidade (`pinActiveOS`, `allowMoveSystem`).

- **Objetivo principal:** Maximizar o total de bytes mantidos **estacionários** (`bytesSaved`) — equivalente a minimizar bytes copiados e desgaste **TBW** em SSDs SATA/NVMe.
- **Prioridade de estabilidade:** Partições críticas recebem bônus estacionário adicional (`EFI`: 16 GiB; `MSR`: 1 GiB) para evitar relocação desnecessária de bootloaders e metadados Windows.
- **Desempate:** Menor quantidade de partições movidas (`movedCount`), seguido do menor deslocamento total em LBAs (`totalShiftLBAs`).
- **Complexidade:** $O(n^2)$ sobre o número de partições de topo (tipicamente $n \le 128$ em GPT, $n \le 4$ em MBR), executando em menos de milissegundos.
- **Modos de execução:** Se uma solução válida existir mantendo o Windows ativo fixo (`pinActiveOS = true`), o plano é marcado como `online`. Caso o início do Windows ativo precise ser deslocado (ex.: cenário `win-right-of-linux`), o planejador gera a solução marcando `offline_preos_required`.

## Escalonamento em Fases sem Colisão (2-Pass Move Sweep)

Em `buildSchedule` (`internal/planner/planner.go`), toda reorganização é compilada em 4 fases estritamente ordenadas para impedir colisões intermediárias entre vizinhas:

1. **Fase 1 — Reduções no lugar (`OpShrink`):** Libera espaço reduzindo partições que diminuirão de tamanho antes de qualquer cópia.
2. **Fase 2 — Varredura esquerda (`OpMove` crescente):** Para todas as partições cujo `target < start`, move em ordem crescente de índice usando `CopyForward` (início → fim), garantindo segurança mesmo com auto-sobreposição.
3. **Fase 3 — Varredura direita (`OpMove` decrescente):** Para todas as partições cujo `target > start`, move em ordem decrescente de índice usando `CopyBackward` (fim → início) quando há auto-sobreposição (`target <= oldEnd`).
4. **Fase 4 — Expansões no lugar (`OpExtend`):** Expande as partições alvo ocupando o espaço já contíguo.

As faixas de **TRIM/UNMAP** (`TrimRangesAfterCommit`) não entram no meio da cópia: ficam diferidas para execução **pós-commit**, depois da gravação e `fsync` da tabela de partições final.

## Verificação Formal Independente (`VerifyPlan`)

`planner.VerifyPlan` não confia no planejador: simula independentemente cada `Operation` em ordem de `StepNumber` a partir de `BeforeDisk` e valida 8 predicados:

1. `NO_OVERLAP` — Nenhuma sobreposição entre partições em nenhuma etapa intermediária ou final.
2. `IN_BOUNDS` — Todas as partições permanecem dentro de `[FirstUsableLBA, LastUsableLBA]`.
3. `COPY_DIRECTION` — Toda operação com auto-sobreposição usa a direção segura (`CopyForward` para esquerda, `CopyBackward` para direita).
4. `MIN_SIZE` — Nenhuma partição é reduzida abaixo do tamanho mínimo seguro (`MinSizeBytes` ou heurística de margem quando `UsedKnown` é verdadeiro).
5. `SSD_ALIGNMENT` — Toda partição movida ou redimensionada respeita `Disk.AlignSectors()`.
6. `EXACT_POST_STATE` — O estado simulado ao final coincide exatamente com `AfterDisk`.
7. `TRIM_SAFETY` — Faixas TRIM só existem para SSD com TRIM suportado, estão dentro dos limites utilizáveis e não interceptam nenhuma partição final.
8. `ORDER_PRESERVED` — A ordem relativa de todas as partições de topo é preservada (e partições lógicas MBR permanecem inalteradas).

Por fim, calcula o SHA-256 canônico sobre `DiskID`, `GoalSummary`, `ExecutionMode`, `Operations`, `BeforeDisk`, `AfterDisk` e `TrimRangesAfterCommit`, gravando em `PlanHash` e exigindo confirmação explícita na aplicação (`--confirm-hash` na CLI; `CONFIRMAR` + hash na UI).

## Tabelas GPT / MBR e Sondagem de Filesystems

- **GPT (`internal/table/gpt.go`):**
  - Codificação/decodificação exata de **GUIDs mixed-endian** (primeiros 3 campos little-endian, últimos 2 big-endian).
  - Cálculo e verificação independente de **CRC32 do array de entradas** e **CRC32 do cabeçalho** (tanto primário quanto backup no final do disco).
  - Fallback automático para a GPT de backup se o cabeçalho primário estiver corrompido.
  - Preservação de atributos, GUIDs únicos, nomes UTF-16LE e cabeçalhos estendidos.
- **MBR / EBR (`internal/table/mbr.go`):**
  - Leitura/escrita das 4 entradas primárias e travessia da cadeia de partições estendidas/lógicas (EBR) com proteção contra ciclos e limite de profundidade.
- **Sondagem (`internal/table/probe.go`):**
  - Detecta `LUKS`, `BitLocker`, `NTFS` (incluindo `HiddenSectors`), `ReFS`, `exFAT`, `FAT32`, `XFS`, `ext2/3/4` (extraindo blocos usados/livres do superbloco), `Linux Swap` e `Btrfs`.
  - Faz leituras em janela alinhada a 4 KiB para compatibilidade com dispositivos 4Kn estritos.

## Recuperação de Falhas via Journal Atômico

Antes da primeira modificação em disco, `ExecutePlan` executa:

1. `CaptureTableBackup`: lê os setores iniciais (`LBA 0..min(34, total)-1`) e os últimos `min(33, total)` setores (backup GPT) para `PrimaryBackup` e `BackupData`.
2. `SaveJournalAtomic`: serializa o `Journal` em `<caminho>.tmp`, executa `Sync()`, fecha, faz `os.Rename` atômico e sincroniza o diretório pai.
3. Durante a execução, atualiza `CurrentStepIndex`, `StepPhase` (`pending`, `fs_shrunk`, `copying`, `copied`, `table_committed`, `fs_extended`, `done`) e `CopiedBytes` em checkpoints periódicos (`DefaultCheckpointEveryBytes = 16 MiB`, chunks de `DefaultChunkSize = 4 MiB`).
4. Em caso de interrupção (Ctrl+C, erro de I/O, queda de energia):
   - `ResumeFromJournal` re-verifica o plano embutido no journal, reconstrói a geometria das etapas concluídas e termina as pendentes.
   - `RestoreTableBackup` grava de volta os setores binários originais capturados e executa `Sync()`.

## Backend Win32 (Windows)

Em `internal/win32/`:
- **Abertura física (`disk_windows.go`):** `\\.\PhysicalDriveN` com `FILE_FLAG_WRITE_THROUGH` para escrita direta e validação rigorosa de alinhamento de setor.
- **IOCTLs de consulta e manutenção (`ioctl_windows.go`):**
  - `IOCTL_DISK_GET_DRIVE_GEOMETRY_EX` (tamanho total e setor lógico)
  - `IOCTL_STORAGE_QUERY_PROPERTY` (`StorageDeviceProperty`, `StorageAccessAlignmentProperty`, `StorageDeviceSeekPenaltyProperty`, `StorageDeviceTrimProperty`)
  - `IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES` (`DeviceDsmAction_Trim`, pós-commit)
  - `IOCTL_DISK_UPDATE_PROPERTIES` (recarregar tabela no kernel após commit)
- **Volumes e NTFS (`volume_windows.go`):**
  - `IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS` (mapeia partição → volume)
  - `FSCTL_GET_NTFS_VOLUME_DATA` e `FSCTL_GET_VOLUME_BITMAP` (consulta de tamanho mínimo seguro)
  - `FSCTL_LOCK_VOLUME`, `FSCTL_DISMOUNT_VOLUME`, `FSCTL_ALLOW_EXTENDED_DASD_IO`, `FSCTL_UNLOCK_VOLUME`
  - `FSCTL_SHRINK_VOLUME` com mudança de arquivos no meio (`ShrinkPrepare` → `FSCTL_MOVE_FILE` → `ShrinkCommit`, com `ShrinkAbort` em caso de falha)
  - `FSCTL_EXTEND_VOLUME` para expansão online de NTFS
- **Elevação UAC (`elevation_windows.go`):** Verificação via `TokenElevation` e relançamento via `ShellExecuteW` com verbo `"runas"`.
- **Linux ext2/ext3/ext4:** Sem WSL (o `wsl --mount` não anexa o disco do Windows em execução). Aumentar = só a entrada da tabela cresce, com nota no plano para rodar `sudo resize2fs` no Linux; mover = cópia bit a bit pelo motor; reduzir = recusado pelo planejador em disco real.

## Modelo de Segurança do Servidor Local

O servidor em `internal/server/server.go` foi projetado para evitar exposição externa e ataques CSRF/DNS-rebinding:

- **Bind restrito a loopback:** Escuta exclusivamente em `127.0.0.1:<porta>`.
- **Validação de `Host` e `Origin`:** Rejeita qualquer cabeçalho `Host` fora de `127.0.0.1`, `localhost` ou `::1` e bloqueia requisições com `Origin` cruzado ou de outra porta (`HTTP 403`).
- **Token de sessão criptográfico:** Gera 32 bytes via `crypto/rand` (hex de 64 caracteres) por execução; endpoints `/api/*` exigem `X-Session-Token` ou `Authorization: Bearer <token>` validado em tempo constante (`crypto/subtle.ConstantTimeCompare`). O parâmetro `?token=` é aceito **apenas** no stream SSE `GET /api/jobs/{id}/events`.
- **Confirmação explícita para escrita:** `POST /api/apply` exige confirmação explícita (`CONFIRMAR`) e verificação do `plan_hash`.
- **Plano guardado no servidor:** cada plano gerado fica guardado no servidor pelo `plan_id`; `POST /api/apply` recebe só `plan_id` + `plan_hash` e executa a cópia guardada. O plano nunca volta do navegador, porque números de 64 bits (como os atributos GPT da WinRE, `0x8000000000000001`) perdem precisão no JavaScript e mudariam o hash. Planos são descartados sempre que os discos são relidos.
- **Cabeçalhos de segurança:** Middleware aplica cabeçalhos defensivos em todas as respostas HTTP.
