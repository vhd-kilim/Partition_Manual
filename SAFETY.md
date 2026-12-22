# Guia de Segurança e Limitações

Este documento detalha as regras de segurança aplicadas pelo **Partition Manual**, suas limitações conhecidas e os procedimentos recomendados antes e depois de qualquer operação de disco.

> **Recomendação essencial:** **Sempre faça backup completo e verificado de todos os seus arquivos importantes (em outro disco físico ou nuvem) antes de executar alterações em discos reais.** Embora o programa possua verificação formal SHA-256, backup automático de tabela GPT/MBR e journal atômico, falhas de energia, cabos instáveis, setores defeituosos em HDD/SSD ou encerramento forçado do sistema durante cópias de dados podem causar perda irrecuperável.

## Regras Online vs Offline (Pre-OS)

| Situação | Classificação | Comportamento do Partition Manual |
| :--- | :--- | :--- |
| Reduzir/expandir partição de dados ou mover partição não ativa (ex.: `WinRE`, `Ubuntu` desmontado) mantendo o **início** do Windows ativo fixo | `online` | Permitido diretamente no Windows com elevação de administrador e lock/dismount dos volumes afetados. |
| Deslocar o **início** (`StartLBA`) da partição ativa do Windows (`IsActiveOS == true`), ex.: `win-right-of-linux` | `offline_preos_required` | **Recusado** pela interface quando o Windows que está rodando é o do disco (não dá para mover o início do sistema em uso). O motor também bloqueia (`ErrOfflineModeRequired`) sem `--allow-offline`, destinado a arquivos de imagem ou a um ambiente offline (WinPE). |
| Partições críticas (`EFI`, `MSR`, `WinRE`) | Protegidas | O planejador mantém `EFI` e `MSR` estacionárias por bônus de custo e só permite mover partições protegidas quando `AllowMovingSystemPartitions` está habilitado. |

> Se você mover uma partição **NTFS de boot** ou o **início** do Windows em ambiente offline, o setor oculto do BPB (`HiddenSectors`) é atualizado automaticamente por `UpdateNTFSHiddenSectors`, mas o BCD/GRUB pode ainda exigir reparo dependendo do firmware UEFI e da ordem de boot.

## Redução NTFS em 2 Fases (Win32)

Para volumes NTFS no Windows, `internal/win32` e `internal/ntfsmove` fazem a redução em três etapas:

1. **`ShrinkPrepare`:** a partir daqui o NTFS não grava mais nada além do novo limite.
2. **Mudança dos arquivos:** o programa lê a MFT, acha tudo o que ocupa clusters além do limite (arquivos, pastas, fluxos alternativos e a própria MFT) e leva para o espaço livre do começo com `FSCTL_MOVE_FILE`. Quem move é o próprio driver NTFS, então uma queda de energia no meio não corrompe arquivos.
3. **`ShrinkCommit`:** confirma o novo tamanho. Se algo não pôde ser movido, o programa emite **`ShrinkAbort`**, diz qual arquivo impediu e não corta nada.

- `pagefile.sys`, `swapfile.sys` e `hiberfil.sys` em uso não saem do lugar com o Windows ligado. Se estiverem no caminho, o plano já é gerado para o Modo Pré-OS.
- Pontos de restauração (VSS) no caminho podem impedir o corte. O programa avisa, mas não os apaga sozinho: apague em *Proteção do Sistema > Configurar > Excluir*.
- O tamanho mínimo é o espaço em uso mais uma folga (1 GiB no Windows em uso), sem passar por cima do que o NTFS não deixa mover (`$LogFile`, `$Bitmap`, `$MFTMirr` e o início da `$MFT`), que normalmente fica nos primeiros 3 a 4 GB.
- Depois de mudar só o tamanho, o Windows é avisado com `IOCTL_DISK_GROW_PARTITION`, sem desmontar o volume. Partições movidas recebem de volta a mesma letra.
- Mantenha sempre margem de segurança livre na partição de origem (`C:`) para o funcionamento estável do Windows.

## Partições Linux ext2 / ext3 / ext4

O programa não usa WSL. O `wsl --mount` não consegue anexar o disco onde o próprio Windows está rodando, e o Windows não tem driver para alterar o conteúdo de um ext4. Por isso:

- **Aumentar uma partição Linux:** o programa aumenta somente a partição na tabela GPT/MBR (o conteúdo não é tocado). Depois, inicie o Linux e rode `sudo resize2fs /dev/<partição>` (ex.: `sudo resize2fs /dev/nvme0n1p5`). Aumentar ext4 com ele montado é seguro. Até lá o Linux funciona normalmente, só sem usar o espaço novo. O plano mostra esse lembrete nas notas.
- **Mover uma partição Linux:** é feito cópia bit a bit pelo motor (com journal), sem precisar entender o ext4.
- **Reduzir uma partição Linux:** é **recusado** em disco real. Reduzir ext4 exige reorganizar o sistema de arquivos antes de cortar a partição; faça isso pelo próprio Linux (ex.: pendrive GParted Live) e depois use o espaço livre aqui.
- **Cuidados:** desligue o Linux por completo (sem hibernação) antes de reorganizar a partição pelo Windows.

## Limitações Conhecidas

- **BitLocker e LUKS (criptografia de volume):**
  - `ProbeFilesystem` identifica cabeçalhos `BitLocker` (`-FVE-FS-`) e `LUKS` (`LUKS\xba\xbe`) e marca `IsEncrypted = true`.
  - O planejador **recusa expandir automaticamente** volumes `LUKS` criptografados.
  - Para partições com BitLocker, suspenda ou descriptografe o volume antes de redimensionar ou mover no Windows e guarde sua chave de recuperação.
- **Partições lógicas MBR / contêiner estendido:**
  - A leitura e escrita preservam cadeias EBR válidas (com proteção contra ciclos), mas o planejador **não reorganiza nem redimensiona partições lógicas** dentro de um contêiner estendido MBR (`checkMBRProtected` bloqueia operações em partições estendidas/lógicas). Use GPT sempre que possível em sistemas modernos.
- **Sistemas de arquivos `Btrfs`, `XFS`, `ReFS`, `exFAT` e `FAT32`:**
  - São detectados corretamente pela sondagem de superbloco/boot sector.
  - No Windows, apenas **NTFS** (nativo Win32) tem suporte completo de redução/expansão do sistema de arquivos; ext2/3/4 só é aumentado na tabela (veja acima); para `FAT32`/`exFAT`/`ReFS` apenas expansão ou ferramentas externas/offline são aplicáveis conforme suporte do SO.
- **Sem criação automática de mídia Pre-OS (WinPE):**
  - O modo `offline_preos_required` informa claramente a necessidade de execução offline, mas não grava nem altera automaticamente um pendrive WinPE/Linux Live.

## Criar, apagar, formatar, converter, clonar e recuperar

- A partição do Windows em uso e a que inicia o computador (EFI ou a ativa do MBR) nunca podem ser apagadas nem formatadas, nem o disco delas usado como destino de clone.
- Antes de cada escrita o programa relê a tabela. Se o disco mudou desde que foi mostrado, nada é feito. Volumes com arquivos abertos também interrompem a operação antes de qualquer perda.
- **Clone de disco:** o destino é apagado. A tabela dele só é gravada no fim, então uma cópia interrompida deixa um disco vazio, e a origem é apenas lida. O clone de um disco com Windows tem os mesmos identificadores do original e por isso termina desligado (offline): desligue o computador, tire o disco antigo e ligue só com o novo. Discos com BitLocker são recusados.
- **MBR → GPT:** em discos de dados, os arquivos não saem do lugar. No disco do Windows, a placa-mãe precisa passar para UEFI, ou o computador não liga.
- **Recuperar partição:** só funciona enquanto o começo da partição não foi regravado. A busca não escreve nada.
- **Ainda não suportado:** apagar partições lógicas (dentro da estendida) e recuperar arquivos soltos.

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

Ao lado do journal ficam arquivos `.redo0`, `.redo1` e `.boot` enquanto uma partição está sendo movida por cima de si mesma. Eles são necessários para retomar sem corromper dados: não os apague nem os separe do journal.

Pela interface não é preciso nada disso: ao abrir o programa depois de uma interrupção, aparece o aviso **"Uma movimentação ficou pela metade"** com o botão **Continuar movimentação**. Até lá a partição fica inacessível de propósito e o programa não aceita outros planos nesse disco. Não formate a partição, mesmo que o Windows peça.

### Opção 1: Retomar a operação interrompida (recomendado se o disco estiver saudável)

```bash
partition-manual recover --journal caminho.journal.json --image disco.img
# Ou no Windows para disco físico (Admin):
PartitionManual.exe recover --journal partition-manual-plan-XXXX.journal.json --disk 0
```

> Adicione `--allow-offline` apenas se o plano original tiver sido marcado como `offline_preos_required`.

### Opção 2: Restaurar a tabela de partições GPT/MBR original

Use `--restore-backup` se você deseja reverter a tabela GPT/MBR para o estado exato capturado antes do início da operação (o programa recusa `--restore-backup` quando uma partição ficou movida pela metade, porque nesse caso só **retomar** pelo journal recupera os dados).

```bash
partition-manual recover --journal caminho.journal.json --image disco.img --restore-backup
```

## Garantias de Segurança do Modo Pré-OS (WinRE RAM-Disk)

- **Boot único (`bcdedit /bootsequence`):** A entrada padrão do Windows **nunca** é modificada. Se o computador perder energia ou reiniciar abruptamente, ele volta diretamente para o Windows normal (sem loop de boot).
- **Bloqueio por BitLocker (fail-closed):** O agendamento é bloqueado se o volume de staging (`C:`) ou qualquer partição afetada pelo plano estiver criptografada com BitLocker / Criptografia de dispositivo e o Windows não confirmar que a proteção está desligada ou suspensa. A partição conta como criptografada pela assinatura `-FVE-FS-` lida direto do disco (`IsEncrypted`), mesmo que o Windows a mostre como NTFS por estar destrancada. O status é consultado via `Win32_EncryptableVolume` (também cobre a Criptografia de dispositivo do Windows Home), com `Get-BitLockerVolume` como alternativa; se a consulta falhar ou a partição não tiver letra, o agendamento fica bloqueado. Suspenda a proteção antes de agendar (`Suspend-BitLocker -MountPoint C: -RebootCount 0` ou `manage-bde -protectors -disable C: -RebootCount 0`), tenha a chave de recuperação anotada e reative depois com `Resume-BitLocker -MountPoint C:`.
- **Energia e reinício:** Faça backup antes. Uma queda de energia enquanto a partição do Windows está sendo movida no Modo Pré-OS pode deixar o Windows sem iniciar: o journal e os registros de retomada ficam na pasta `PartitionManual-Journal` de uma partição que não foi mexida, e a retomada exige iniciar por um pendrive WinPE e rodar `PartitionManual.exe recover --journal X:\PartitionManual-Journal\<plano>.journal.json --disk N --allow-offline`. Se ocorrer um erro (sem queda de energia), o Modo Pré-OS não reinicia: ele continua tentando terminar a movimentação. Mantenha o notebook na tomada. Depois de agendar, use **Reiniciar** (botão "Reiniciar agora" ou Iniciar → Reiniciar), nunca **Desligar**: com a Inicialização Rápida, o Windows desliga meio hibernado e alterar o disco nesse estado pode corromper arquivos.
- **Identificação por identidade imutável:** No WinPE os números de disco e letras de unidade mudam; o executor localiza o disco apenas por `TableType` + `SizeBytes` + `LogicalSectorSize` + `DiskGUID`/`MBRSignature`, e resolve volumes por extent LBA exato (com retry PnP).
- **Liberação de espaço antes da execução:** Assim que o WinPE sobe em RAM (`X:\`), o `PartitionManualPreOS.wim` temporário (~500 MB) é removido antes do shrink/move de `C:`.
- **Compatibilidade de arquitetura:** A versão 32-bit em Windows 64-bit é bloqueada no agendamento Pré-OS para evitar incompatibilidade com o WinRE 64-bit.
- **Reparo condicional de boot:** Em UEFI/GPT, o `PARTUUID` é preservado (e se a partição EFI se mover, roda `bcdboot /f UEFI /p` preservando a ordem Linux/GRUB). Em BIOS/MBR, se o Windows mudar de posição inicial, roda `bcdboot /f BIOS`.

### Boas práticas antes de aplicar em disco físico

1. Conecte notebooks na tomada (evite operar apenas na bateria).
2. Desative suspensão/hibernação temporariamente.
3. Feche programas e janelas que mantenham arquivos abertos nos volumes envolvidos.
4. Guarde o arquivo `.journal.json` em **outro disco/unidade** diferente do disco que está sendo reorganizado.
5. Revise o mapa "Antes / Depois" e a lista de etapas do plano antes de clicar em aplicar.
