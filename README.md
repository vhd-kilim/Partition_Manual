# Partition Manual

Gerenciador e reorganizador seguro de partições em Go puro (**zero dependências externas**, Go 1.24) com foco em **HDD, SATA SSD e NVMe SSD**, cenários de **dual-boot (Windows + Linux / Windows 10 + Windows 11)**, verificação formal independente e recuperação atômica por journal.

> **Aviso de segurança:** Alterações diretas em discos físicos (`\\.\PhysicalDriveN`) envolvem risco inerente de perda de dados em caso de falha de energia, hardware defeituoso ou uso incorreto. **Sempre faça backup completo dos dados importantes antes de modificar discos físicos.**

## Download Direto (Windows — sem compilar)

Não é necessário instalar Go nem compilar nada para usar no Windows:

1. Acesse a página de [Releases](https://github.com/vhd-kilim/Partition_Manual/releases/latest).
2. Baixe o pacote pronto:
   - **`PartitionManual-v1.2.2-windows-amd64.zip`** — recomendado (Windows 10/11 64-bit).
   - **`PartitionManual-v1.2.2-windows-386.zip`** — sistemas Windows 32-bit.
3. Extraia o arquivo `.zip` em qualquer pasta.
4. Dê duplo clique em **`PartitionManual.exe`**. O programa pede permissão de administrador (aviso do Windows/UAC) e abre a interface no navegador já mostrando os discos do computador.
5. *(Opcional)* Verifique a integridade do download usando `SHA256SUMS.txt`:
   ```powershell
   certutil -hashfile PartitionManual-v1.2.2-windows-amd64.zip SHA256
   ```

Não é preciso WSL, Linux nem nenhum outro programa instalado: tudo é feito com as APIs nativas do Windows.

## Principais Recursos

- **Reduz até o espaço realmente usado (a partir da v1.3.0-beta.1, nas [versões de teste](https://github.com/vhd-kilim/Partition_Manual/releases)):** antes de cortar uma partição NTFS, o programa leva os arquivos que estão no final para o espaço livre do começo, inclusive no `C:` com o Windows ligado. O Gerenciamento de Disco costuma parar bem antes. Se `pagefile.sys` ou `hiberfil.sys` estiverem no caminho, o plano vai para o Modo Pré-OS.
- **Modo Pré-OS em RAM (estilo AOMEI — move até o Windows ativo!):** Quando um plano precisa deslocar o início da partição do Windows em uso (`offline_preos_required`) — ou quando arquivos travados impedem o shrink online — o programa prepara uma cópia temporária do **`Winre.wim`**, injeta o executável e o plano verificado (SHA-256) via `DISM`, agenda **uma única reinicialização** (`bcdedit /bootsequence`, sem risco de loop de boot), executa toda a movimentação com o Windows desligado e volta automaticamente ao Windows.
- **Controle total (4 abas):** Transferir espaço entre SOs, Redimensionar partição, Compactar & Alinhar SSD e **Mover Partição** (posicionar qualquer partição em qualquer ponto do SSD/HD deslocando vizinhas automaticamente).
- **Reorganização inteligente com otimização de TBW (SSD):** Planejador por programação dinâmica ($O(n^2)$) que encontra a alocação válida que **minimiza bytes movidos** (e portanto desgaste de escrita TBW em SATA SSD e NVMe SSD), mantendo partições críticas (como `EFI` e `MSR`) estacionárias sempre que possível.
- **Alinhamento de 1 MiB e suporte a 4Kn:** Todas as partições movidas ou redimensionadas são alinhadas ao múltiplo ótimo (`1 MiB` e ao menos um setor físico completo), suportando discos **512n, 512e e 4Kn nativos**.
- **TRIM/UNMAP pós-commit seguro:** Faixas liberadas são agendadas para TRIM (`IOCTL_STORAGE_MANAGE_DATA_SET_ATTRIBUTES`) **somente após** o commit da tabela GPT/MBR e validação formal de que não sobrepõem nenhuma partição final nem metadados da tabela.
- **Verificação formal independente (8 invariantes):** Re-simula cada etapa do plano antes de emitir o `plan_hash` SHA-256 (`NO_OVERLAP`, `IN_BOUNDS`, `COPY_DIRECTION`, `MIN_SIZE`, `SSD_ALIGNMENT`, `EXACT_POST_STATE`, `TRIM_SAFETY`, `ORDER_PRESERVED`).
- **Execução segura com journal atômico:** Salva backup binário da tabela GPT/MBR primária e secundária antes de qualquer escrita, grava checkpoints atômicos (`.tmp` → `fsync` → `rename`) e permite retomar operações interrompidas ou restaurar a tabela original.
- **Interface web local embutida + CLI completa:** Servidor loopback em `127.0.0.1` protegido por token aleatório de 32 bytes e checagem de `Origin`, além de subcomandos CLI roteirizáveis para inspeção, planejamento, verificação, aplicação, Pré-OS e recuperação.

## Como o programa funciona

- A interface mostra **apenas os discos reais do computador**. Não existe modo de simulação.
- Sem permissão de administrador, o programa não consegue ler os discos: a tela mostra só o botão **Reabrir como administrador**.
- Cada plano é guardado pelo próprio servidor (`plan_id` + `plan_hash` SHA-256) e **nunca** passa pelo JavaScript de volta ao backend, evitando arredondamento de atributos GPT de 64 bits (como `WinRE`). Se o disco mudar (ou o programa for reaberto), o plano antigo é descartado (`409`) e um novo é gerado automaticamente.
- Depois de cada aplicação (com sucesso ou erro) os discos são lidos de novo e o mapa mostra o estado real.
- O início da partição do Windows que está rodando nunca é movido online: o botão **Agendar no Modo Pré-OS (Reiniciar)** prepara a execução segura em RAM no próximo boot.
- Para desenvolvimento e testes, a CLI aceita `--image arquivo.img` (um arquivo de imagem de disco em vez do disco físico).

## Fluxos Dual-Boot Suportados

1. **Windows 11 → Ubuntu (atravessando WinRE):** Reduz `Windows 11` (no lugar), desloca `WinRE` para a esquerda (`CopyForward`), desloca o início do `Ubuntu` para a esquerda e expande o `Ubuntu` — mantendo o `Windows 11` ativo online (seu início não muda).
2. **Ubuntu → Windows 11 (atravessando WinRE):** Reduz `Ubuntu` (ou aproveita espaço livre existente), desloca `WinRE` para a direita (`CopyBackward` se houver auto-sobreposição) e expande `Windows 11`.
3. **Windows à direita do Linux:** Quando transferir espaço exigiria mover o **início** do Windows ativo, o planejador classifica o plano como `offline_preos_required` e o motor bloqueia a execução online sem `--allow-offline`.
4. **Compactação e realinhamento 4Kn:** Reúne lacunas dispersas e realinha partições para múltiplos de `1 MiB` com mínimo movimento de bytes.

> **Nota sobre partições Linux (ext2/ext3/ext4):** O Windows não consegue alterar o conteúdo de um sistema de arquivos ext4, e o WSL não consegue anexar o disco onde o próprio Windows está rodando. Por isso:
> - **Aumentar** uma partição Linux: o programa aumenta a partição na tabela. Depois, inicie o Linux e rode `sudo resize2fs /dev/<partição>` (por exemplo `sudo resize2fs /dev/nvme0n1p5`) para o ext4 ocupar o espaço novo. Isso é seguro e funciona com o Linux ligado. Até lá o Linux continua funcionando normalmente, só sem usar o espaço extra.
> - **Reduzir** uma partição Linux: não é feito pelo Windows. Reduza-a pelo próprio Linux (por exemplo com um pendrive do GParted Live) e depois use o espaço livre aqui.

## Compilação e Execução

Requer apenas **Go 1.24** (zero dependências externas).

```bash
# Verificar código e rodar todos os testes (com race detector)
make vet
make test-race

# Compilar para Windows (x64)
make build-windows
# Saída: dist/PartitionManual.exe

# Compilar para Linux (x64)
make build-linux
# Saída: dist/partition-manual

# Ou executar toda a bateria (vet + test-race + builds)
make verify-all
```

> No Windows, `cmd/partition-manual/app.manifest` define DPI `PerMonitorV2`, compatibilidade Windows 10/11 e `requestedExecutionLevel="asInvoker"`; ao abrir a interface sem privilégios, o próprio programa pede elevação (UAC) e reabre como administrador. Opcionalmente, ferramentas externas como `rsrc` ou `windres` podem embutir o manifesto em um arquivo `.syso` antes do build.

## Uso Rápido pela CLI

```bash
# Iniciar a interface gráfica (no Windows, com os discos do computador)
partition-manual gui

# Desenvolvimento: gerar uma imagem GPT de 64 MiB para testes (ferramenta separada, não faz parte do programa)
go run ./tools/mkimage -scenario dualboot-win11-ubuntu -out test.img

# Desenvolvimento: abrir a interface sobre um arquivo de imagem em vez do disco físico
./dist/partition-manual gui --image test.img

# Inspecionar layout, alinhamento e diagnóstico de espaçamento
./dist/partition-manual inspect --image test.img

# Planejar transferência de 6 MiB de Windows 11 (p3) para Ubuntu (p5) atravessando WinRE (p4)
./dist/partition-manual plan transfer \
  --image test.img \
  --source p3 \
  --target p5 \
  --amount-mb 6 \
  --allow-system=true \
  --out plan.json

# Verificar formalmente o plano e seu hash SHA-256
./dist/partition-manual verify --plan plan.json

# Aplicar o plano na imagem (exige o hash exato do plano)
./dist/partition-manual apply \
  --plan plan.json \
  --image test.img \
  --journal test.img.journal.json \
  --confirm-hash <PLAN_HASH>

# Recuperação: retomar do journal OU restaurar backup original GPT/MBR
./dist/partition-manual recover --journal test.img.journal.json --image test.img
./dist/partition-manual recover --journal test.img.journal.json --image test.img --restore-backup
```

> Nota: ao abrir um arquivo com `--image`, `table.ReadDiskLayout` lê diretamente da tabela GPT/MBR e atribui IDs posicionais (`p1`..`pN`; na imagem `dualboot-win11-ubuntu`, `p3` = Windows 11, `p4` = WinRE, `p5` = Ubuntu). Use `inspect --image` para confirmar os IDs exatos antes de planejar.

## Documentação Adicional

- [ARCHITECTURE.md](ARCHITECTURE.md) — Arquitetura de pacotes, algoritmo DP, agendamento sem colisão, GPT/MBR, journal, Win32 e modelo de segurança.
- [SAFETY.md](SAFETY.md) — Regras online vs offline Pre-OS, NTFS em 2 fases, partições Linux ext2/3/4, limitações (LUKS/BitLocker/MBR estendida), TRIM e procedimentos de recuperação.
- [AI_VERIFICATION_GUIDE.md](AI_VERIFICATION_GUIDE.md) — Checklist reproduzível e schema de auditoria (`/api/audit`) para verificação automatizada do repositório.
