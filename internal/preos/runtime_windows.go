//go:build windows

package preos

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

func defaultRunnerDeps() RunnerDeps {
	return RunnerDeps{
		InitWinPE: func(ctx context.Context, logf func(string)) error {
			wpeinit := filepath.Join(windowsDir(), "System32", "wpeinit.exe")
			if _, err := os.Stat(wpeinit); err != nil {
				return nil
			}
			logf("Inicializando drivers de armazenamento WinPE (wpeinit)...")
			_, err := runTool(ctx, 45*time.Second, wpeinit)
			time.Sleep(1500 * time.Millisecond)
			return err
		},

		FindAndOpenDisk: func(plan model.Plan, imagePath string, logf func(string)) (engine.BlockDevice, model.Disk, error) {
			if imagePath != "" {
				sec := plan.BeforeDisk.LogicalSectorSize
				if sec == 0 {
					sec = 512
				}
				dev, err := engine.OpenFileDevice(imagePath, sec, false)
				if err != nil {
					return nil, model.Disk{}, err
				}
				logf(fmt.Sprintf("Imagem aberta: %s (setor %d B)", imagePath, sec))
				return dev, plan.BeforeDisk, nil
			}

			logf("Localizando disco alvo pela identidade (GUID / Assinatura MBR / tamanho)...")
			diskNum, matched, err := win32.FindDiskByIdentity(plan.BeforeDisk)
			if err != nil {
				return nil, model.Disk{}, err
			}
			logf(fmt.Sprintf("Disco localizado: PhysicalDrive%d (%s)", diskNum, matched.Model))
			dev, err := win32.OpenPhysicalDisk(diskNum, true)
			if err != nil {
				return nil, model.Disk{}, err
			}
			return dev, matched, nil
		},

		DeleteStagingWIM: func(meta *Meta, targetDisk model.Disk, logf func(string)) error {
			if meta == nil || meta.StagingPartEndLBA < meta.StagingPartStartLBA || meta.StagingPartEndLBA == 0 {
				return nil
			}
			stDiskNum := targetDisk.DiskNumber
			if meta.StagingDiskGUID != "" || meta.StagingMBRSignature != 0 {
				probe := model.Disk{
					TableType:         targetDisk.TableType,
					SizeBytes:         meta.StagingDiskSize,
					LogicalSectorSize: meta.StagingSectorSize,
					DiskGUID:          meta.StagingDiskGUID,
					MBRSignature:      meta.StagingMBRSignature,
				}
				if probe.TableType == model.TableUnknown {
					if meta.StagingDiskGUID != "" {
						probe.TableType = model.TableGPT
					} else {
						probe.TableType = model.TableMBR
					}
				}
				if num, _, err := win32.FindDiskByIdentity(probe); err == nil {
					stDiskNum = num
				}
			}
			sec := meta.StagingSectorSize
			if sec == 0 {
				sec = targetDisk.LogicalSectorSize
			}
			volRoot, err := win32.FindVolumeRootForExtent(stDiskNum, sec, meta.StagingPartStartLBA, meta.StagingPartEndLBA)
			if err != nil {
				return err
			}
			relDir := meta.StagingRelDir
			if relDir == "" {
				relDir = DefaultStagingRelDir
			}
			wimName := meta.WIMFilename
			if wimName == "" {
				wimName = DefaultWIMFilename
			}
			wimPath := filepath.Join(volRoot, relDir, wimName)
			if err := os.Remove(wimPath); err == nil {
				logf("WIM temporario removido antes da movimentacao: " + wimPath)
			} else if !os.IsNotExist(err) {
				return err
			}
			_ = os.Remove(filepath.Join(volRoot, relDir, DefaultSDIFilename))
			return nil
		},

		FindStationaryJournalDir: func(plan model.Plan, targetDisk model.Disk) (string, bool) {
			part, ok := FindStationaryJournalPartition(plan)
			if !ok {
				return "", false
			}
			sec := plan.BeforeDisk.LogicalSectorSize
			if sec == 0 {
				sec = targetDisk.LogicalSectorSize
			}
			volRoot, err := win32.FindVolumeRootForExtent(targetDisk.DiskNumber, sec, part.StartLBA, part.EndLBA)
			if err != nil {
				return "", false
			}
			return filepath.Join(volRoot, JournalDirName), true
		},

		RepairBoot: func(plan model.Plan, targetDisk model.Disk, logf func(string)) ([]string, error) {
			needed, isMBR, efiMoved, winAfter := NeedsWindowsBootRepair(plan)
			if !needed {
				if !isMBR {
					return []string{"UEFI/GPT: PARTUUID do Windows preservado; nao foi necessario reescrever a entrada UEFI."}, nil
				}
				return nil, nil
			}
			bcdboot := systemToolPath("bcdboot.exe")
			sec := plan.AfterDisk.LogicalSectorSize
			if sec == 0 {
				sec = targetDisk.LogicalSectorSize
			}

			winRoot, err := win32.FindVolumeRootForExtent(targetDisk.DiskNumber, sec, winAfter.StartLBA, winAfter.EndLBA)
			if err != nil {
				return nil, fmt.Errorf("nao foi possivel localizar o volume Windows na nova posicao LBA %d..%d: %w", winAfter.StartLBA, winAfter.EndLBA, err)
			}
			winLetter, cleanWin, err := win32.EnsureVolumeDriveLetter(winRoot)
			if err != nil {
				return nil, fmt.Errorf("nao foi possivel obter letra de unidade para o Windows (%s): %w", winRoot, err)
			}
			defer cleanWin()
			winDir := winLetter + `\Windows`

			if isMBR {
				logf("BIOS/MBR: reconstruindo bootmgr/BCD via bcdboot (/f BIOS)...")
				var bootPart model.Partition
				for _, p := range plan.AfterDisk.Partitions {
					if p.MBRBootable {
						bootPart = p
						break
					}
				}
				if bootPart.ID == "" {
					bootPart = winAfter
				}
				bootRoot, bErr := win32.FindVolumeRootForExtent(targetDisk.DiskNumber, sec, bootPart.StartLBA, bootPart.EndLBA)
				if bErr != nil {
					bootRoot = winRoot
				}
				bootLetter := winLetter
				if !strings.EqualFold(bootRoot, winRoot) {
					if bl, cleanBoot, blErr := win32.EnsureVolumeDriveLetter(bootRoot); blErr == nil {
						bootLetter = bl
						defer cleanBoot()
					}
				}
				out, rErr := runTool(context.Background(), 30*time.Second, bcdboot, winDir, "/s", bootLetter, "/f", "BIOS")
				if rErr != nil {
					return nil, fmt.Errorf("bcdboot /f BIOS falhou: %w (%s)", rErr, strings.TrimSpace(out))
				}
				return []string{"BIOS/MBR: bootmgr e BCD reconstruidos com bcdboot /f BIOS."}, nil
			}

			if efiMoved {
				logf("UEFI/GPT: particao EFI foi movida; atualizando entrada preservando ordem UEFI (/p /d)...")
				out, rErr := runTool(context.Background(), 30*time.Second, bcdboot, winDir, "/p", "/d")
				if rErr == nil {
					return []string{"UEFI/GPT: arquivos EFI atualizados preservando a ordem de boot (/p /d)."}, nil
				}
				logf("aviso: bcdboot /p /d falhou (" + strings.TrimSpace(out) + "); tentando via letra explicita da particao EFI...")
				var efiPart model.Partition
				for _, p := range plan.AfterDisk.Partitions {
					if p.OSRole == model.RoleEFI {
						efiPart = p
						break
					}
				}
				if efiPart.ID == "" {
					return nil, fmt.Errorf("bcdboot /p /d falhou e particao EFI nao encontrada: %w", rErr)
				}
				efiRoot, eErr := win32.FindVolumeRootForExtent(targetDisk.DiskNumber, sec, efiPart.StartLBA, efiPart.EndLBA)
				if eErr != nil {
					return nil, fmt.Errorf("nao foi possivel localizar a particao EFI movida: %w", eErr)
				}
				efiLetter, cleanEFI, elErr := win32.EnsureVolumeDriveLetter(efiRoot)
				if elErr != nil {
					return nil, fmt.Errorf("nao foi possivel montar a particao EFI movida: %w", elErr)
				}
				defer cleanEFI()
				out2, rErr2 := runTool(context.Background(), 30*time.Second, bcdboot, winDir, "/s", efiLetter, "/f", "UEFI", "/p")
				if rErr2 != nil {
					return nil, fmt.Errorf("bcdboot /s %s /f UEFI /p falhou: %w (%s)", efiLetter, rErr2, strings.TrimSpace(out2))
				}
				return []string{"UEFI/GPT: arquivos EFI atualizados com /s " + efiLetter + " /f UEFI /p."}, nil
			}
			return nil, nil
		},

		CleanupBCD: func(meta *Meta, logf func(string)) error {
			if meta == nil {
				return nil
			}
			bcdedit := systemToolPath("bcdedit.exe")
			if meta.BCDEntryGUID != "" {
				_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/delete", meta.BCDEntryGUID, "/f")
			}
			if meta.RamdiskSDIGUID != "" {
				_, _ = runTool(context.Background(), 10*time.Second, bcdedit, "/delete", meta.RamdiskSDIGUID, "/f")
			}
			logf("Entradas temporarias do BCD removidas.")
			return nil
		},

		WriteResultToWindows: func(meta *Meta, plan model.Plan, res *RunResult, logf func(string)) error {
			target := plan.AfterDisk
			if meta != nil && meta.StagingPartEndLBA != 0 {
				target = model.Disk{
					SizeBytes:         meta.StagingDiskSize,
					LogicalSectorSize: meta.StagingSectorSize,
					DiskGUID:          meta.StagingDiskGUID,
					MBRSignature:      meta.StagingMBRSignature,
					TableType:         model.TableMBR,
				}
				if meta.StagingDiskGUID != "" {
					target.TableType = model.TableGPT
				}
			}
			if target.TableType == "" {
				return fmt.Errorf("sem metadados para localizar o Windows")
			}
			diskNum, matched, err := win32.FindDiskByIdentity(target)
			if err != nil {
				return err
			}
			volRoot := ""
			for _, start := range stagingStartCandidates(meta, plan) {
				for _, p := range matched.Partitions {
					if volRoot != "" || p.StartLBA != start || p.Filesystem != model.FSNTFS {
						continue
					}
					if root, fErr := win32.FindVolumeRootForExtent(diskNum, matched.LogicalSectorSize, p.StartLBA, p.EndLBA); fErr == nil {
						if _, sErr := os.Stat(filepath.Join(root, "Windows")); sErr == nil {
							volRoot = root
						}
					}
				}
			}
			if volRoot == "" {
				return fmt.Errorf("particao do Windows nao encontrada para gravar o resultado")
			}
			relDir := DefaultStagingRelDir
			if meta != nil && meta.StagingRelDir != "" {
				relDir = meta.StagingRelDir
			}
			outDir := filepath.Join(volRoot, relDir)
			if err := writeJSONFileAtomic(filepath.Join(outDir, resultFilename), res); err != nil {
				return err
			}
			_ = os.WriteFile(filepath.Join(outDir, logFilename), []byte(strings.Join(res.LogLines, "\r\n")+"\r\n"), 0o600)
			_ = os.Remove(filepath.Join(outDir, pendingFilename))
			_ = os.Remove(filepath.Join(outDir, stagedPlanFile))
			logf("Resultado salvo em " + filepath.Join(outDir, resultFilename))
			return nil
		},

		Reboot: func(logf func(string)) error {
			logf("Executando wpeutil reboot...")
			if _, err := runTool(context.Background(), 15*time.Second, systemToolPath("wpeutil.exe"), "reboot"); err == nil {
				return nil
			}
			_, err := runTool(context.Background(), 15*time.Second, systemToolPath("shutdown.exe"), "/r", "/t", "0")
			return err
		},
	}
}
