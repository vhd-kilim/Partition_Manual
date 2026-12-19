# Guia de Segurança e Limitações

Este documento detalha as regras de segurança aplicadas pelo **Partition Manual**, suas limitações conhecidas e os procedimentos recomendados antes e depois de qualquer operação de disco.

> **Recomendação essencial:** **Sempre faça backup completo e verificado de todos os seus arquivos importantes (em outro disco físico ou nuvem) antes de executar alterações em discos reais.** Embora o programa possua verificação formal SHA-256, backup automático de tabela GPT/MBR e journal atômico, falhas de energia, cabos instáveis, setores defeituosos em HDD/SSD ou encerramento forçado do sistema durante cópias de dados podem causar perda irrecuperável.

## Regras Online vs Offline (Pre-OS)

| Situação | Classificação | Comportamento do Partition Manual |
| :--- | :--- | :--- |
| Reduzir/expandir partição de dados ou mover partição não ativa (ex.: `WinRE`, `Ubuntu` desmontado) mantendo o **início** do Windows ativo fixo | `online` | Permitido diretamente no Windows com elevação de administrador e lock/dismount dos volumes afetados. |
| Deslocar o **início** (`StartLBA`) da partição ativa do Windows (`IsActiveOS == true`), ex.: `win-right-of-linux` | `offline_preos_required` | **Bloqueado por padrão** pelo motor (`ErrOfflineModeRequired`). Só prossegue se `--allow-offline` for passado explicitamente (destinado a imagens `.img` ou ambiente offline/Pre-OS). |
| Partições críticas (`EFI`, `MSR`, `WinRE`) | Protegidas | O planejador mantém `EFI` e `MSR` estacionárias por bônus de custo e só permite mover partições protegidas quando `AllowMovingSystemPartitions` está habilitado. |

> Se você mover uma partição **NTFS de boot** ou o **início** do Windows em ambiente offline, o setor oculto do BPB (`HiddenSectors`) é atualizado automaticamente por `UpdateNTFSHiddenSectors`, mas o BCD/GRUB pode ainda exigir reparo dependendo do firmware UEFI e da ordem de boot.

## Redução NTFS em 2 Fases (Win32)

Para volumes NTFS no Windows, `internal/win32/volume_windows.go` utiliza `FSCTL_SHRINK_VOLUME` em duas etapas seguras:

1. **Fase 1 (`ShrinkPrepare`):** O driver NTFS move clusters ocupados além do novo limite para dentro da faixa alvo.
2. **Fase 2 (`ShrinkCommit`):** Confirma o novo tamanho do volume (`NewNumberOfSectors = 0` no payload). Caso o commit falhe, o código emite automaticamente **`ShrinkAbort`** para reverter a preparação sem deixar o volume em estado pendente.

Observações importantes:
- Arquivos imóveis do Windows (como `pagefile.sys`, `hiberfil.sys` e pontos de restauração VSS) limitam o quanto uma partição NTFS pode ser reduzida. O tamanho mínimo seguro é consultado via `FSCTL_GET_NTFS_VOLUME_DATA` e `FSCTL_GET_VOLUME_BITMAP`.
- Mantenha sempre margem de segurança livre na partição de origem (`C:`) para o funcionamento estável do Windows.

## Partições Linux ext2 / ext3 / ext4 via WSL2

No Windows, o redimensionamento de filesystems `ext2`, `ext3` e `ext4` é feito pelo helper `internal/win32/wsl_windows.go`:

- Requer **WSL2 instalado** com uma distribuição Linux contendo `e2fsprogs` (`e2fsck` e `resize2fs`).
- O disco físico é anexado em modo bruto (`wsl.exe --mount \\.\PHYSICALDRIVE<N> --bare`), verificado com `e2fsck -f -y`, redimensionado com `resize2fs` e desmontado automaticamente via `defer`.
- **Cuidados:**
  - Não deixe a partição Linux montada no WSL2 ou em uso por hibernação/fast-startup.
  - Desligue completamente o Linux (sem hibernação) antes de reorganizar a partição pelo Windows.
  - Em imagens `.img` (`IsSimulated: true`), o motor usa apenas `image-metadata` (não invoca WSL2 nem Win32).

## Limitações Conhecidas

- **BitLocker e LUKS (criptografia de volume):**
  - `ProbeFilesystem` identifica cabeçalhos `BitLocker` (`-FVE-FS-`) e `LUKS` (`LUKS\xba\xbe`) e marca `IsEncrypted = true`.
  - O planejador **recusa expandir automaticamente** volumes `LUKS` criptografados.
  - Para partições com BitLocker, suspenda ou descriptografe o volume antes de redimensionar ou mover no Windows e guarde sua chave de recuperação.
- **Partições lógicas MBR / contêiner estendido:**
  - A leitura e escrita preservam cadeias EBR válidas (com proteção contra ciclos), mas o planejador **não reorganiza nem redimensiona partições lógicas** dentro de um contêiner estendido MBR (`checkMBRProtected` bloqueia operações em partições estendidas/lógicas). Use GPT sempre que possível em sistemas modernos.
- **Sistemas de arquivos `Btrfs`, `XFS`, `ReFS`, `exFAT` e `FAT32`:**
  - São detectados corretamente pela sondagem de superbloco/boot sector.
  - No Windows, apenas **NTFS** (nativo Win32) e **ext2/3/4** (via WSL2) têm suporte completo de redução/expansão automática pelo executor; para `FAT32`/`exFAT`/`ReFS` apenas expansão ou ferramentas externas/offline são aplicáveis conforme suporte do SO.
- **Sem criação automática de mídia Pre-OS (WinPE):**
  - O modo `offline_preos_required` informa claramente a necessidade de execução offline, mas não grava nem altera automaticamente um pendrive WinPE/Linux Live.

## Segurança de TRIM / UNMAP em SSDs

Em SSDs SATA e NVMe:
- O TRIM é emitido **exclusivamente após** o commit e `fsync` da tabela GPT/MBR atualizada.
- O verificador formal (`TRIM_SAFETY`) garante que nenhuma faixa TRIM:
  1. Seja emitida para discos que não sejam SSD ou não suportem TRIM (`TrimSupported == false`);
  2. Ultrapasse `[FirstUsableLBA, LastUsableLBA]` (protegendo MBR protetora, GPT primária e GPT de backup);
  3. Sobreponha qualquer partição existente no estado final (`AfterDisk`).
- Durante a execução de uma cópia interrompida, as faixas de espaço liberado só são descartadas ao concluir o plano inteiro.

## Proteção contra Adulteração e Execução Acidental

- Todo plano carrega um `plan_hash` **SHA-256** calculado sobre o disco inicial, disco final, operações, modo de execução e faixas TRIM.
- Tanto `verify` quanto `apply` re-executam `planner.VerifyPlan` e comparam o hash recalculado com o `plan_hash` salvo no JSON — qualquer edição manual faz o plano ser rejeitado.
- Na CLI, `apply` exige `--confirm-hash <hash>` idêntico ao hash verificado.
- Na interface web local, `POST /api/apply` exige o token da sessão, validação `Origin`/`Host` loopback e confirmação explícita (`CONFIRMAR`).

## Procedimento de Recuperação com Journal

Sempre que uma execução for iniciada com `apply`, um arquivo `.journal.json` é criado atomicamente (por padrão `<imagem>.journal.json` ou `partition-manual-<plan_id>.journal.json`). Ele contém:
- O plano completo verificado (`plan`);
- O backup binário dos setores iniciais (`primary_backup`: LBA 0..33) e finais (`backup_data`: últimos 33 setores, backup GPT);
- O último checkpoint (`current_step_index`, `step_phase`, `copied_bytes`).

### Opção 1: Retomar a operação interrompida (recomendado se o disco estiver saudável)

```bash
partition-manual recover --journal caminho.journal.json --image disco.img
# Ou no Windows para disco físico (Admin):
PartitionManual.exe recover --journal partition-manual-plan-XXXX.journal.json --disk 0
```

> Adicione `--allow-offline` apenas se o plano original tiver sido marcado como `offline_preos_required`.

### Opção 2: Restaurar a tabela de partições GPT/MBR original

Use `--restore-backup` se você deseja reverter a tabela GPT/MBR para o estado exato capturado antes do início da operação (atenção: se uma cópia de dados de `OpMove` já tiver deslocado bytes parcialmente no disco, **retomar** pelo journal é preferível a restaurar cegamente a tabela antiga).

```bash
partition-manual recover --journal caminho.journal.json --image disco.img --restore-backup
```

### Boas práticas antes de aplicar em disco físico

1. Conecte notebooks na tomada (evite operar apenas na bateria).
2. Desative suspensão/hibernação temporariamente.
3. Feche programas e janelas que mantenham arquivos abertos nos volumes envolvidos.
4. Guarde o arquivo `.journal.json` em **outro disco/unidade** diferente do disco que está sendo reorganizado.
5. Teste primeiro o fluxo desejado usando `--demo` ou uma imagem `.img` de teste.
