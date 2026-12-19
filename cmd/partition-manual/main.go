package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/server"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

const appVersion = "1.0.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "erro: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return cmdGUI(nil)
	}

	switch args[0] {
	case "gui":
		return cmdGUI(args[1:])
	case "inspect":
		return cmdInspect(args[1:])
	case "plan":
		return cmdPlan(args[1:])
	case "verify":
		return cmdVerify(args[1:])
	case "apply":
		return cmdApply(args[1:])
	case "recover":
		return cmdRecover(args[1:])
	case "create-test-image":
		return cmdCreateTestImage(args[1:])
	case "version", "--version", "-v":
		fmt.Printf("partition-manual v%s\n", appVersion)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("subcomando desconhecido %q", args[0])
	}
}

func printUsage() {
	fmt.Print(`Partition Manual v` + appVersion + ` — Gerenciador e Reorganizador Seguro de Partições (HDD / SATA SSD / NVMe SSD)

Uso:
  partition-manual [subcomando] [flags]
  (sem argumentos, inicia o modo "gui")

Subcomandos:
  gui [--demo] [--scenario NOME] [--image ARQ.img] [--port 0] [--no-browser]
      Inicia a interface web local em 127.0.0.1 protegida por token e abre o navegador.

  inspect [--disk N | --image ARQ.img | --scenario NOME] [--json]
      Lê a tabela GPT/MBR, mídia (HDD/SSD/NVMe), suporte TRIM, alinhamento 1 MiB,
      lacunas (gaps) e diagnóstico de fragmentação/espaçamento.

  plan transfer --source ID --target ID --amount-mb N [--use-existing-free] [--allow-system=true]
                [--image ARQ.img | --scenario NOME | --disk N] [--out plan.json]
      Planeja a transferência de espaço entre duas partições (inclusive com partições
      intermediárias como WinRE), minimizando bytes gravados (TBW) em SSDs via DP.

  plan resize --partition ID --size-mb N [--allow-system=true]
              [--image ARQ.img | --scenario NOME | --disk N] [--out plan.json]
      Planeja o redimensionamento de uma partição reorganizando vizinhas se necessário.

  plan compact [--after ID] [--realign=true] [--allow-system=true]
               [--image ARQ.img | --scenario NOME | --disk N] [--out plan.json]
      Compacta lacunas não alocadas dispersas e opcionalmente realinha partições a 1 MiB.

  verify --plan plan.json
      Executa verificação formal independente (8 invariantes) e confere integridade SHA-256.

  apply --plan plan.json [--image ARQ.img | --disk N] [--journal ARQ.journal.json]
        [--allow-offline] --confirm-hash HASH
      Executa um plano verificado com journal atômico, backup GPT/MBR e TRIM pós-commit.

  recover --journal ARQ.journal.json [--image ARQ.img | --disk N] [--restore-backup] [--allow-offline]
      Restaura o backup original da tabela GPT/MBR (--restore-backup) ou retoma a execução
      a partir do último checkpoint do journal.

  create-test-image --scenario NOME --out teste.img
      Gera uma imagem GPT real de 64 MiB para testes E2E seguros sem tocar discos físicos.
      Cenários: dualboot-win11-ubuntu, dual-windows-10-11, fragmented-nvme-4kn, win-right-of-linux

  version
      Exibe a versão do programa.

  help | -h | --help
      Exibe esta ajuda.
`)
}

func cmdGUI(args []string) error {
	fs := flag.NewFlagSet("gui", flag.ContinueOnError)
	demo := fs.Bool("demo", false, "Usar cenários de simulação em memória")
	scenario := fs.String("scenario", "", "Cenário inicial (demo ou imagem)")
	imagePath := fs.String("image", "", "Abrir imagem de disco real (.img/.raw)")
	port := fs.Int("port", 0, "Porta local em 127.0.0.1 (0 = automática)")
	noBrowser := fs.Bool("no-browser", false, "Não abrir navegador automaticamente")
	if err := fs.Parse(args); err != nil {
		return err
	}

	srv, err := server.New(server.Options{
		Port:      *port,
		Demo:      *demo,
		Scenario:  *scenario,
		ImagePath: *imagePath,
		Version:   appVersion,
	})
	if err != nil {
		return fmt.Errorf("falha ao inicializar servidor: %w", err)
	}

	url, err := srv.Start()
	if err != nil {
		return fmt.Errorf("falha ao iniciar servidor: %w", err)
	}

	fmt.Fprintf(os.Stdout, "Partition Manual v%s iniciado.\n", appVersion)
	fmt.Fprintf(os.Stdout, "URL: %s\n", url)
	fmt.Fprintln(os.Stdout, "Pressione Ctrl+C para encerrar com segurança.")
	_ = os.Stdout.Sync()

	if !*noBrowser {
		if err := openBrowser(url); err != nil {
			fmt.Fprintf(os.Stderr, "aviso: não foi possível abrir o navegador automaticamente: %v\n", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("falha ao encerrar servidor: %w", err)
	}
	return nil
}

func cmdInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	diskNum := fs.Int("disk", -1, "Número do disco físico Windows (ex.: 0)")
	imagePath := fs.String("image", "", "Caminho para imagem binária (.img/.raw)")
	scenario := fs.String("scenario", "", "Nome do cenário de simulação")
	asJSON := fs.Bool("json", false, "Emitir saída JSON estruturada")
	if err := fs.Parse(args); err != nil {
		return err
	}

	disk, err := loadTargetDisk(*diskNum, *imagePath, *scenario, true)
	if err != nil {
		return err
	}
	diag := planner.DiagnoseDisk(disk)

	if *asJSON {
		return writeJSONStdout(struct {
			Disk      model.Disk             `json:"disk"`
			Diagnosis model.SpacingDiagnosis `json:"diagnosis"`
		}{
			Disk:      disk,
			Diagnosis: diag,
		})
	}

	printDiskSummary(disk, diag)
	return nil
}

func cmdPlan(args []string) error {
	if len(args) == 0 {
		return errors.New("especifique o tipo de plano: transfer, resize ou compact")
	}
	switch args[0] {
	case "transfer":
		return cmdPlanTransfer(args[1:])
	case "resize":
		return cmdPlanResize(args[1:])
	case "compact":
		return cmdPlanCompact(args[1:])
	default:
		return fmt.Errorf("subcomando de plano desconhecido %q (use transfer, resize ou compact)", args[0])
	}
}

func cmdPlanTransfer(args []string) error {
	fs := flag.NewFlagSet("plan transfer", flag.ContinueOnError)
	sourceID := fs.String("source", "", "ID da partição de origem (ex.: p3 ou p-win11)")
	targetID := fs.String("target", "", "ID da partição de destino (ex.: p5 ou p-ubuntu)")
	amountMB := fs.Uint64("amount-mb", 0, "Quantidade a transferir em MiB")
	useExistingFree := fs.Bool("use-existing-free", false, "Usar espaço livre existente antes de reduzir a origem")
	allowSystem := fs.Bool("allow-system", true, "Permitir mover partições de sistema protegidas (ex.: WinRE)")
	diskNum := fs.Int("disk", -1, "Número do disco físico Windows")
	imagePath := fs.String("image", "", "Caminho para imagem binária (.img/.raw)")
	scenario := fs.String("scenario", "", "Nome do cenário de simulação")
	outPath := fs.String("out", "", "Gravar plano JSON neste arquivo")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *sourceID == "" || *targetID == "" {
		return errors.New("--source e --target são obrigatórios")
	}
	amountBytes, err := mibToBytes(*amountMB)
	if err != nil || amountBytes == 0 {
		return errors.New("--amount-mb deve ser um inteiro positivo válido")
	}

	disk, err := loadTargetDisk(*diskNum, *imagePath, *scenario, true)
	if err != nil {
		return err
	}
	if err := ensurePartitionExists(disk, *sourceID); err != nil {
		return err
	}
	if err := ensurePartitionExists(disk, *targetID); err != nil {
		return err
	}

	plan, err := planner.PlanTransfer(disk, model.TransferRequest{
		SourcePartitionID:           *sourceID,
		TargetPartitionID:           *targetID,
		AmountBytes:                 amountBytes,
		UseExistingFreeFirst:        *useExistingFree,
		AllowMovingSystemPartitions: *allowSystem,
		PreferOnlineMode:            true,
	})
	if err != nil {
		return err
	}

	return outputPlan(plan, *outPath)
}

func cmdPlanResize(args []string) error {
	fs := flag.NewFlagSet("plan resize", flag.ContinueOnError)
	partID := fs.String("partition", "", "ID da partição (ex.: p5 ou p-ubuntu)")
	sizeMB := fs.Uint64("size-mb", 0, "Novo tamanho desejado em MiB")
	allowSystem := fs.Bool("allow-system", true, "Permitir mover partições de sistema protegidas (ex.: WinRE)")
	diskNum := fs.Int("disk", -1, "Número do disco físico Windows")
	imagePath := fs.String("image", "", "Caminho para imagem binária (.img/.raw)")
	scenario := fs.String("scenario", "", "Nome do cenário de simulação")
	outPath := fs.String("out", "", "Gravar plano JSON neste arquivo")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *partID == "" {
		return errors.New("--partition é obrigatório")
	}
	newSizeBytes, err := mibToBytes(*sizeMB)
	if err != nil || newSizeBytes == 0 {
		return errors.New("--size-mb deve ser um inteiro positivo válido")
	}

	disk, err := loadTargetDisk(*diskNum, *imagePath, *scenario, true)
	if err != nil {
		return err
	}
	if err := ensurePartitionExists(disk, *partID); err != nil {
		return err
	}

	plan, err := planner.PlanResize(disk, model.ResizeRequest{
		PartitionID:                 *partID,
		NewSizeBytes:                newSizeBytes,
		AllowMovingSystemPartitions: *allowSystem,
		PreferOnlineMode:            true,
	})
	if err != nil {
		return err
	}

	return outputPlan(plan, *outPath)
}

func cmdPlanCompact(args []string) error {
	fs := flag.NewFlagSet("plan compact", flag.ContinueOnError)
	afterID := fs.String("after", "", "Opcional: concentrar o espaço livre imediatamente após esta partição")
	realign := fs.Bool("realign", true, "Realinhar partições movidas/desalinhadas em múltiplos de 1 MiB")
	allowSystem := fs.Bool("allow-system", true, "Permitir mover partições de sistema protegidas (ex.: WinRE)")
	diskNum := fs.Int("disk", -1, "Número do disco físico Windows")
	imagePath := fs.String("image", "", "Caminho para imagem binária (.img/.raw)")
	scenario := fs.String("scenario", "", "Nome do cenário de simulação")
	outPath := fs.String("out", "", "Gravar plano JSON neste arquivo")
	if err := fs.Parse(args); err != nil {
		return err
	}

	disk, err := loadTargetDisk(*diskNum, *imagePath, *scenario, true)
	if err != nil {
		return err
	}
	if *afterID != "" {
		if err := ensurePartitionExists(disk, *afterID); err != nil {
			return err
		}
	}

	plan, err := planner.PlanCompact(disk, model.CompactRequest{
		KeepFreeAfterPartitionID:    *afterID,
		RealignTo1MiB:               *realign,
		AllowMovingSystemPartitions: *allowSystem,
	})
	if err != nil {
		return err
	}

	return outputPlan(plan, *outPath)
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	planPath := fs.String("plan", "", "Caminho do arquivo plan.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *planPath == "" {
		return errors.New("--plan é obrigatório")
	}

	plan, err := loadPlanFile(*planPath)
	if err != nil {
		return err
	}

	origHash := strings.TrimSpace(plan.PlanHash)
	verifyErr := planner.VerifyPlan(&plan)

	fmt.Printf("Plano: %s\n", plan.PlanID)
	fmt.Printf("Objetivo: %s\n", plan.GoalSummary)
	fmt.Printf("Modo de execução: %s\n", plan.ExecutionMode)
	fmt.Printf("Reorganização necessária: %t\n", plan.Diagnosis.ReorganizationRequired)
	fmt.Println("Verificações formais:")
	for _, c := range plan.SafetyChecks {
		status := "FALHA"
		if c.Passed {
			status = "OK"
		}
		fmt.Printf("  [%s] %s (%s): %s\n", status, c.Name, c.Code, c.Detail)
	}

	if verifyErr != nil {
		return verifyErr
	}
	if origHash != "" && !strings.EqualFold(origHash, plan.PlanHash) {
		return fmt.Errorf("adulteração detectada: plan_hash do arquivo (%s) difere do hash recalculado (%s)", origHash, plan.PlanHash)
	}

	fmt.Printf("Hash SHA-256 verificado: %s\n", plan.PlanHash)
	fmt.Println("Resultado: plano APROVADO em todas as invariantes.")
	return nil
}

func cmdApply(args []string) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	planPath := fs.String("plan", "", "Caminho do arquivo plan.json verificado")
	imagePath := fs.String("image", "", "Caminho para imagem binária (.img/.raw)")
	diskNum := fs.Int("disk", -1, "Número do disco físico Windows")
	journalPath := fs.String("journal", "", "Caminho do journal de recuperação atômica")
	allowOffline := fs.Bool("allow-offline", false, "Autorizar execução de planos marcados como offline_preos_required")
	confirmHash := fs.String("confirm-hash", "", "Hash SHA-256 exato do plano (obrigatório)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *planPath == "" {
		return errors.New("--plan é obrigatório")
	}
	if strings.TrimSpace(*confirmHash) == "" {
		return errors.New("--confirm-hash é obrigatório para confirmar a execução do plano")
	}
	if err := requireSingleDeviceTarget(*diskNum, *imagePath); err != nil {
		return err
	}

	plan, err := loadPlanFile(*planPath)
	if err != nil {
		return err
	}

	origHash := strings.TrimSpace(plan.PlanHash)
	if err := planner.VerifyPlan(&plan); err != nil {
		return fmt.Errorf("plano rejeitado na verificação formal: %w", err)
	}
	if origHash != "" && !strings.EqualFold(origHash, plan.PlanHash) {
		return fmt.Errorf("adulteração detectada: plan_hash do arquivo (%s) difere do hash recalculado (%s)", origHash, plan.PlanHash)
	}
	if !strings.EqualFold(strings.TrimSpace(*confirmHash), plan.PlanHash) {
		return fmt.Errorf("confirm-hash não confere (informado=%s, esperado=%s)", strings.TrimSpace(*confirmHash), plan.PlanHash)
	}
	if plan.ExecutionMode == model.ExecOfflinePreOSRequired && !*allowOffline {
		return errors.New("este plano exige execução offline/Pre-OS (offline_preos_required); use --allow-offline apenas em imagem de teste ou ambiente offline")
	}

	jPath := *journalPath
	if jPath == "" {
		if *imagePath != "" {
			jPath = *imagePath + ".journal.json"
		} else {
			jPath = fmt.Sprintf("partition-manual-%s.journal.json", plan.PlanID)
		}
	}

	dev, err := openTargetDevice(*diskNum, *imagePath, plan.BeforeDisk.LogicalSectorSize)
	if err != nil {
		return err
	}
	defer func() { _ = dev.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := engine.ExecutePlan(ctx, dev, &plan, engine.ExecOptions{
		JournalPath:           jPath,
		AllowOfflineExecution: *allowOffline,
		OnProgress:            printProgressStderr,
	})
	if err != nil {
		return fmt.Errorf("execução interrompida (journal em %s): %w", jPath, err)
	}

	return writeJSONStdout(res)
}

func cmdRecover(args []string) error {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	journalPath := fs.String("journal", "", "Caminho do arquivo .journal.json")
	imagePath := fs.String("image", "", "Caminho para imagem binária (.img/.raw)")
	diskNum := fs.Int("disk", -1, "Número do disco físico Windows")
	restoreBackup := fs.Bool("restore-backup", false, "Restaurar backup binário original da tabela GPT/MBR")
	allowOffline := fs.Bool("allow-offline", false, "Autorizar retomada de planos offline_preos_required")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *journalPath == "" {
		return errors.New("--journal é obrigatório")
	}
	if err := requireSingleDeviceTarget(*diskNum, *imagePath); err != nil {
		return err
	}

	j, err := engine.LoadJournal(*journalPath)
	if err != nil {
		return err
	}

	sectorSize := j.SectorSize
	if sectorSize == 0 {
		sectorSize = j.Plan.BeforeDisk.LogicalSectorSize
	}
	if sectorSize == 0 {
		sectorSize = 512
	}

	dev, err := openTargetDevice(*diskNum, *imagePath, sectorSize)
	if err != nil {
		return err
	}
	defer func() { _ = dev.Close() }()

	if *restoreBackup {
		if err := engine.RestoreTableBackup(dev, j); err != nil {
			return fmt.Errorf("falha ao restaurar backup GPT/MBR: %w", err)
		}
		return writeJSONStdout(map[string]any{
			"restored":     true,
			"journal_path": *journalPath,
			"plan_id":      j.PlanID,
			"plan_hash":    j.PlanHash,
			"sector_size":  sectorSize,
		})
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := engine.ResumeFromJournal(ctx, dev, *journalPath, engine.ExecOptions{
		JournalPath:           *journalPath,
		AllowOfflineExecution: *allowOffline,
		OnProgress:            printProgressStderr,
	})
	if err != nil {
		return err
	}

	return writeJSONStdout(res)
}

func cmdCreateTestImage(args []string) error {
	fs := flag.NewFlagSet("create-test-image", flag.ContinueOnError)
	scenario := fs.String("scenario", "dualboot-win11-ubuntu", "Cenário (dualboot-win11-ubuntu, dual-windows-10-11, fragmented-nvme-4kn, win-right-of-linux)")
	outPath := fs.String("out", "", "Caminho do arquivo .img de saída")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("--out é obrigatório")
	}

	disk, err := engine.CreateTestDiskImage(*outPath, *scenario)
	if err != nil {
		return err
	}

	partIDs := make([]string, 0, len(disk.Partitions))
	for _, p := range disk.Partitions {
		partIDs = append(partIDs, p.ID)
	}

	return writeJSONStdout(struct {
		Path         string      `json:"path"`
		Scenario     string      `json:"scenario"`
		Disk         *model.Disk `json:"disk"`
		PartitionIDs []string    `json:"partition_ids"`
		Note         string      `json:"note"`
	}{
		Path:         *outPath,
		Scenario:     *scenario,
		Disk:         disk,
		PartitionIDs: partIDs,
		Note:         "Ao inspecionar/planejar com --image, os IDs lidos diretamente da tabela GPT/MBR são p1..pN.",
	})
}

func loadTargetDisk(diskNum int, imagePath, scenario string, allowDefaultDemo bool) (model.Disk, error) {
	chosen := 0
	if diskNum >= 0 {
		chosen++
	}
	if imagePath != "" {
		chosen++
	}
	if scenario != "" {
		chosen++
	}
	if chosen > 1 {
		return model.Disk{}, errors.New("informe apenas um entre --disk, --image ou --scenario")
	}

	if imagePath != "" {
		return loadDiskFromImage(imagePath)
	}
	if diskNum >= 0 {
		if !win32.WindowsSupported() {
			return model.Disk{}, errors.New("acesso direto a disco físico (--disk) está disponível apenas no Windows; use --image ou --scenario")
		}
		disks, err := win32.EnumerateDisks()
		if err != nil {
			return model.Disk{}, fmt.Errorf("falha ao enumerar discos físicos: %w", err)
		}
		for _, d := range disks {
			if d.DiskNumber == diskNum {
				return d, nil
			}
		}
		return model.Disk{}, fmt.Errorf("disco físico %d não encontrado", diskNum)
	}

	if scenario == "" && !allowDefaultDemo {
		return model.Disk{}, errors.New("informe --disk, --image ou --scenario")
	}

	demos := engine.GetDemoDisks()
	if scenario == "" {
		return demos[0], nil
	}
	for _, d := range demos {
		if strings.EqualFold(d.ID, scenario) {
			return d, nil
		}
	}
	names := make([]string, 0, len(demos))
	for _, d := range demos {
		names = append(names, d.ID)
	}
	return model.Disk{}, fmt.Errorf("cenário desconhecido %q (válidos: %s)", scenario, strings.Join(names, ", "))
}

func loadDiskFromImage(path string) (model.Disk, error) {
	f, err := os.Open(path)
	if err != nil {
		return model.Disk{}, fmt.Errorf("falha ao abrir imagem %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return model.Disk{}, fmt.Errorf("falha ao ler metadados de %q: %w", path, err)
	}
	if info.Size() <= 0 {
		return model.Disk{}, fmt.Errorf("imagem %q está vazia", path)
	}
	sizeBytes := uint64(info.Size())

	sectorSize := uint64(512)
	if table.DetectTableType(f, sizeBytes/512, 512) == model.TableUnknown {
		if sizeBytes%4096 == 0 && table.DetectTableType(f, sizeBytes/4096, 4096) != model.TableUnknown {
			sectorSize = 4096
		}
	}
	if sizeBytes%sectorSize != 0 {
		return model.Disk{}, fmt.Errorf("tamanho da imagem %d não é múltiplo de %d bytes", sizeBytes, sectorSize)
	}

	base := filepath.Base(path)
	disk := model.Disk{
		Model:              fmt.Sprintf("Imagem de Disco (%s)", base),
		MediaType:          model.MediaVirtualImage,
		BusType:            model.BusVirtual,
		IsSSD:              true,
		TrimSupported:      true,
		LogicalSectorSize:  sectorSize,
		PhysicalSectorSize: sectorSize,
		TotalSectors:       sizeBytes / sectorSize,
		SizeBytes:          sizeBytes,
		IsSimulated:        true,
	}
	if err := table.ReadDiskLayout(f, &disk); err != nil {
		return model.Disk{}, fmt.Errorf("falha ao ler tabela de partições de %q: %w", path, err)
	}
	if disk.TableType == model.TableUnknown {
		return model.Disk{}, fmt.Errorf("nenhuma tabela de partições GPT ou MBR válida encontrada em %q", path)
	}
	disk.ID = "image:" + base
	return disk, nil
}

func requireSingleDeviceTarget(diskNum int, imagePath string) error {
	if (diskNum >= 0 && imagePath != "") || (diskNum < 0 && imagePath == "") {
		return errors.New("informe exatamente um destino: --image ARQ.img ou --disk N")
	}
	return nil
}

func openTargetDevice(diskNum int, imagePath string, sectorSize uint64) (engine.BlockDevice, error) {
	if imagePath != "" {
		return engine.OpenFileDevice(imagePath, sectorSize, false)
	}
	if !win32.WindowsSupported() {
		return nil, errors.New("escrita em disco físico (--disk) está disponível apenas no Windows")
	}
	return win32.OpenPhysicalDisk(diskNum, true)
}

func ensurePartitionExists(disk model.Disk, id string) error {
	for _, p := range disk.Partitions {
		if p.ID == id {
			return nil
		}
	}
	avail := make([]string, 0, len(disk.Partitions))
	for _, p := range disk.Partitions {
		avail = append(avail, fmt.Sprintf("%s (%s)", p.ID, p.DisplayName()))
	}
	return fmt.Errorf("partição %q não encontrada; disponíveis: %s", id, strings.Join(avail, ", "))
}

func mibToBytes(mib uint64) (uint64, error) {
	if mib > math.MaxUint64/model.OneMiB {
		return 0, errors.New("valor em MiB excede limite uint64")
	}
	return mib * model.OneMiB, nil
}

func loadPlanFile(path string) (model.Plan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return model.Plan{}, fmt.Errorf("falha ao ler plano %q: %w", path, err)
	}
	var plan model.Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return model.Plan{}, fmt.Errorf("JSON de plano inválido em %q: %w", path, err)
	}
	return plan, nil
}

func outputPlan(plan *model.Plan, outPath string) error {
	if outPath == "" {
		return writeJSONStdout(plan)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("falha ao criar diretório para %q: %w", outPath, err)
	}
	raw, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return fmt.Errorf("falha ao serializar plano: %w", err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(outPath, raw, 0o644); err != nil {
		return fmt.Errorf("falha ao gravar plano em %q: %w", outPath, err)
	}

	fmt.Printf("Plano gravado em: %s\n", outPath)
	fmt.Printf("plan_id: %s\n", plan.PlanID)
	fmt.Printf("plan_hash: %s\n", plan.PlanHash)
	fmt.Printf("execution_mode: %s\n", plan.ExecutionMode)
	fmt.Printf("reorganization_required: %t\n", plan.Diagnosis.ReorganizationRequired)
	fmt.Printf("verificado: %t\n", plan.Verified)
	fmt.Printf("operações: %d\n", len(plan.Operations))
	fmt.Printf("bytes a copiar: %s (%d bytes)\n", formatBytesHuman(plan.TotalBytesToCopy), plan.TotalBytesToCopy)
	fmt.Printf("TBW estimado (SSD): %s\n", formatBytesHuman(plan.EstimatedSSDWriteBytes))
	fmt.Printf("objetivo: %s\n", plan.GoalSummary)
	return nil
}

func writeJSONStdout(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printProgressStderr(ev model.ProgressEvent) {
	if ev.Error != "" {
		fmt.Fprintf(os.Stderr, "[ERRO] etapa %d/%d (%s): %s\n", ev.StepNumber, ev.TotalSteps, ev.Phase, ev.Error)
		return
	}
	if ev.Done {
		fmt.Fprintf(os.Stderr, "[100.0%%] concluído: %s\n", ev.Message)
		return
	}
	fmt.Fprintf(os.Stderr, "[%5.1f%%] etapa %d/%d %-8s %-14s %.1f MiB/s | %s\n",
		ev.Percent, ev.StepNumber, ev.TotalSteps, ev.OperationType, ev.Phase, ev.SpeedMBps, ev.Message)
}

func printDiskSummary(disk model.Disk, diag model.SpacingDiagnosis) {
	fmt.Printf("Disco: %s (ID: %s, #%d)\n", disk.Model, disk.ID, disk.DiskNumber)
	fmt.Printf("Tabela: %s | Mídia: %s | Barramento: %s | SSD: %t | TRIM: %t\n",
		strings.ToUpper(string(disk.TableType)), disk.MediaType, disk.BusType, disk.IsSSD, disk.TrimSupported)
	fmt.Printf("Setores: lógico=%d B | físico=%d B | Alinhamento ótimo: %d setores (%s)\n",
		disk.LogicalSectorSize, disk.PhysicalSectorSize, disk.AlignSectors(), formatBytesHuman(disk.AlignSectors()*disk.LogicalSectorSize))
	fmt.Printf("Tamanho total: %s | Intervalo utilizável LBA: [%d .. %d]\n\n",
		formatBytesHuman(disk.SizeBytes), disk.FirstUsableLBA, disk.LastUsableLBA)

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tIDX\tRÓTULO\tFS\tPAPEL\tINÍCIO LBA\tFIM LBA\tTAMANHO\tUSADO\tALINHAMENTO\tFLAGS")
	for _, p := range disk.Partitions {
		used := "-"
		if p.UsedKnown {
			used = formatBytesHuman(p.UsedBytes)
		}
		var flags []string
		if p.IsActiveOS {
			flags = append(flags, "OS-ATIVO")
		}
		if p.IsSystemCritical {
			flags = append(flags, "CRÍTICA")
		}
		if p.IsEncrypted {
			flags = append(flags, "CRIPT")
		}
		if p.IsExtended {
			flags = append(flags, "ESTENDIDA")
		}
		if p.IsLogical {
			flags = append(flags, "LÓGICA")
		}
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\t%s\n",
			p.ID, p.Index, p.DisplayName(), p.Filesystem, p.OSRole,
			p.StartLBA, p.EndLBA, formatBytesHuman(p.SizeBytes), used, p.Alignment, strings.Join(flags, ","))
	}
	_ = tw.Flush()

	fmt.Printf("\nLacunas não alocadas (%d):\n", len(disk.Gaps))
	if len(disk.Gaps) == 0 {
		fmt.Println("  (nenhuma)")
	} else {
		for _, g := range disk.Gaps {
			fmt.Printf("  LBA [%d .. %d] | %s | antes=%q depois=%q\n",
				g.StartLBA, g.EndLBA, formatBytesHuman(g.SizeBytes), g.BeforePartitionID, g.AfterPartitionID)
		}
	}

	fmt.Println("\nDiagnóstico de Espaçamento:")
	fmt.Printf("  Alocação direta bloqueada: %t\n", diag.DirectAllocationBlocked)
	fmt.Printf("  Reorganização necessária: %t\n", diag.ReorganizationRequired)
	fmt.Printf("  Lacunas fragmentadas: %d | Livre total: %s | Maior lacuna contígua: %s\n",
		diag.FragmentedGapCount, formatBytesHuman(diag.TotalUnallocatedBytes), formatBytesHuman(diag.LargestContiguousGapBytes))
	if len(diag.MisalignedPartitionIDs) > 0 {
		fmt.Printf("  Partições desalinhadas (1 MiB): %s\n", strings.Join(diag.MisalignedPartitionIDs, ", "))
	}
	if len(diag.BlockingPartitionIDs) > 0 {
		fmt.Printf("  Partições bloqueadoras: %s\n", strings.Join(diag.BlockingPartitionIDs, ", "))
	}
	for _, reason := range diag.BlockingReasons {
		fmt.Printf("  - %s\n", reason)
	}
}

func formatBytesHuman(b uint64) string {
	const (
		kiB = 1024.0
		miB = 1024.0 * kiB
		giB = 1024.0 * miB
		tiB = 1024.0 * giB
	)
	fb := float64(b)
	switch {
	case fb >= tiB:
		return fmt.Sprintf("%.2f TiB", fb/tiB)
	case fb >= giB:
		return fmt.Sprintf("%.2f GiB", fb/giB)
	case fb >= miB:
		return fmt.Sprintf("%.2f MiB", fb/miB)
	case fb >= kiB:
		return fmt.Sprintf("%.1f KiB", fb/kiB)
	default:
		return fmt.Sprintf("%d B", b)
	}
}
