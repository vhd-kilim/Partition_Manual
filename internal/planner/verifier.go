package planner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/vhd-kilim/Partition_Manual/internal/model"
)

type simPart struct {
	id       string
	startLBA uint64
	endLBA   uint64
	origIdx  int
}

func (s simPart) lenSectors() uint64 {
	if s.endLBA < s.startLBA {
		return 0
	}
	return s.endLBA - s.startLBA + 1
}

type planHashPayload struct {
	DiskID                string              `json:"disk_id"`
	GoalSummary           string              `json:"goal_summary"`
	ExecutionMode         model.ExecutionMode `json:"execution_mode"`
	Operations            []model.Operation   `json:"operations"`
	BeforeDisk            model.Disk          `json:"before_disk"`
	AfterDisk             model.Disk          `json:"after_disk"`
	TrimRangesAfterCommit []model.Gap         `json:"trim_ranges_after_commit,omitempty"`
}

func computePlanHash(plan *model.Plan) (string, error) {
	payload := planHashPayload{
		DiskID:                plan.DiskID,
		GoalSummary:           plan.GoalSummary,
		ExecutionMode:         plan.ExecutionMode,
		Operations:            plan.Operations,
		BeforeDisk:            plan.BeforeDisk,
		AfterDisk:             plan.AfterDisk,
		TrimRangesAfterCommit: plan.TrimRangesAfterCommit,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("falha ao serializar plano para hash: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// VerifyPlan independently simulates every operation in StepNumber order and validates
// overlap safety, bounds, copy directions, minimum sizes, SSD alignment, post-state equality,
// TRIM safety, and partition order preservation. It populates SafetyChecks, PlanHash, and Verified.
func VerifyPlan(plan *model.Plan) error {
	if plan == nil {
		return errors.New("plano nulo não pode ser verificado")
	}

	logSize := diskSectorSize(plan.BeforeDisk)
	alignSectors := plan.BeforeDisk.AlignSectors()
	firstUsable := plan.BeforeDisk.FirstUsableLBA
	lastUsable := plan.BeforeDisk.LastUsableLBA

	beforeTop := sortedTopLevel(plan.BeforeDisk)
	afterTop := sortedTopLevel(plan.AfterDisk)

	beforeByID := make(map[string]model.Partition, len(beforeTop))
	state := make(map[string]*simPart, len(beforeTop))
	beforeOrder := make([]string, len(beforeTop))
	for i, p := range beforeTop {
		beforeByID[p.ID] = p
		state[p.ID] = &simPart{
			id:       p.ID,
			startLBA: p.StartLBA,
			endLBA:   p.EndLBA,
			origIdx:  i,
		}
		beforeOrder[i] = p.ID
	}

	// Track logical partitions remain unchanged.
	logicalUnchanged := true
	beforeLogicals := make(map[string]model.Partition)
	for _, p := range plan.BeforeDisk.Partitions {
		if p.IsLogical {
			beforeLogicals[p.ID] = p
		}
	}
	afterLogicalCount := 0
	for _, p := range plan.AfterDisk.Partitions {
		if p.IsLogical {
			afterLogicalCount++
			bp, ok := beforeLogicals[p.ID]
			if !ok || bp.StartLBA != p.StartLBA || bp.EndLBA != p.EndLBA {
				logicalUnchanged = false
			}
		}
	}
	if afterLogicalCount != len(beforeLogicals) {
		logicalUnchanged = false
	}

	// Track MBR extended containers remain completely unchanged.
	extendedUnchanged := true
	beforeExtended := make(map[string]model.Partition)
	for _, p := range plan.BeforeDisk.Partitions {
		if p.IsExtended {
			beforeExtended[p.ID] = p
		}
	}
	afterExtendedCount := 0
	for _, p := range plan.AfterDisk.Partitions {
		if p.IsExtended {
			afterExtendedCount++
			bp, ok := beforeExtended[p.ID]
			if !ok || bp.StartLBA != p.StartLBA || bp.EndLBA != p.EndLBA {
				extendedUnchanged = false
			}
		}
	}
	if afterExtendedCount != len(beforeExtended) {
		extendedUnchanged = false
	}

	// Validate base geometry consistency between BeforeDisk and AfterDisk.
	geometryErr := ""
	isPow2Sector := func(s uint64) bool {
		return s >= 512 && (s&(s-1)) == 0
	}
	if plan.BeforeDisk.LogicalSectorSize != 0 && !isPow2Sector(plan.BeforeDisk.LogicalSectorSize) {
		geometryErr = fmt.Sprintf("LogicalSectorSize inválido em BeforeDisk: %d (esperado potência de 2 >= 512).", plan.BeforeDisk.LogicalSectorSize)
	} else if plan.AfterDisk.LogicalSectorSize != 0 && !isPow2Sector(plan.AfterDisk.LogicalSectorSize) {
		geometryErr = fmt.Sprintf("LogicalSectorSize inválido em AfterDisk: %d (esperado potência de 2 >= 512).", plan.AfterDisk.LogicalSectorSize)
	} else if plan.AfterDisk.LogicalSectorSize != 0 && plan.BeforeDisk.LogicalSectorSize != 0 && plan.BeforeDisk.LogicalSectorSize != plan.AfterDisk.LogicalSectorSize {
		geometryErr = fmt.Sprintf("LogicalSectorSize divergiu: BeforeDisk=%d vs AfterDisk=%d.", plan.BeforeDisk.LogicalSectorSize, plan.AfterDisk.LogicalSectorSize)
	} else if plan.BeforeDisk.TableType != plan.AfterDisk.TableType {
		geometryErr = fmt.Sprintf("TableType divergiu: BeforeDisk=%s vs AfterDisk=%s.", plan.BeforeDisk.TableType, plan.AfterDisk.TableType)
	} else if plan.BeforeDisk.FirstUsableLBA != plan.AfterDisk.FirstUsableLBA || plan.BeforeDisk.LastUsableLBA != plan.AfterDisk.LastUsableLBA {
		geometryErr = fmt.Sprintf("Limites utilizáveis divergiram: BeforeDisk=[%d, %d] vs AfterDisk=[%d, %d].", plan.BeforeDisk.FirstUsableLBA, plan.BeforeDisk.LastUsableLBA, plan.AfterDisk.FirstUsableLBA, plan.AfterDisk.LastUsableLBA)
	} else if plan.BeforeDisk.TotalSectors != 0 && plan.AfterDisk.TotalSectors != 0 && plan.BeforeDisk.TotalSectors != plan.AfterDisk.TotalSectors {
		geometryErr = fmt.Sprintf("TotalSectors divergiu: BeforeDisk=%d vs AfterDisk=%d.", plan.BeforeDisk.TotalSectors, plan.AfterDisk.TotalSectors)
	} else if plan.BeforeDisk.DiskGUID != "" && plan.AfterDisk.DiskGUID != "" && !strings.EqualFold(plan.BeforeDisk.DiskGUID, plan.AfterDisk.DiskGUID) {
		geometryErr = fmt.Sprintf("DiskGUID divergiu: BeforeDisk=%s vs AfterDisk=%s.", plan.BeforeDisk.DiskGUID, plan.AfterDisk.DiskGUID)
	} else if plan.BeforeDisk.MBRSignature != 0 && plan.AfterDisk.MBRSignature != 0 && plan.BeforeDisk.MBRSignature != plan.AfterDisk.MBRSignature {
		geometryErr = fmt.Sprintf("MBRSignature divergiu: BeforeDisk=0x%08X vs AfterDisk=0x%08X.", plan.BeforeDisk.MBRSignature, plan.AfterDisk.MBRSignature)
	}

	noOverlapOK := true
	noOverlapDetail := "Nenhuma sobreposição detectada em nenhuma etapa."
	inBoundsOK := true
	inBoundsDetail := fmt.Sprintf("Todas as partições permanecem em [%d, %d] em todas as etapas.", firstUsable, lastUsable)
	copyDirOK := true
	copyDirDetail := "Todas as direções de cópia são seguras contra auto-sobreposição."
	minSizeOK := true
	minSizeDetail := "Nenhuma partição foi reduzida abaixo do tamanho mínimo seguro."
	alignOK := true
	alignDetail := fmt.Sprintf("Todas as partições movidas ou redimensionadas respeitam alinhamento de %d setores (%s).", alignSectors, formatBytes(alignSectors*logSize))

	checkState := func(stepDesc string) {
		cur := make([]simPart, 0, len(state))
		for _, sp := range state {
			cur = append(cur, *sp)
			if sp.startLBA > sp.endLBA || sp.startLBA < firstUsable || sp.endLBA > lastUsable {
				if inBoundsOK {
					inBoundsOK = false
					inBoundsDetail = fmt.Sprintf("%s: partição %s [%d, %d] fora dos limites utilizáveis [%d, %d].", stepDesc, sp.id, sp.startLBA, sp.endLBA, firstUsable, lastUsable)
				}
			}
		}
		sort.Slice(cur, func(i, j int) bool {
			if cur[i].startLBA == cur[j].startLBA {
				return cur[i].endLBA < cur[j].endLBA
			}
			return cur[i].startLBA < cur[j].startLBA
		})
		for i := 1; i < len(cur); i++ {
			if cur[i].startLBA <= cur[i-1].endLBA {
				if noOverlapOK {
					noOverlapOK = false
					noOverlapDetail = fmt.Sprintf("%s: sobreposição entre %s [%d, %d] e %s [%d, %d].", stepDesc, cur[i-1].id, cur[i-1].startLBA, cur[i-1].endLBA, cur[i].id, cur[i].startLBA, cur[i].endLBA)
				}
			}
		}
	}

	checkState("Estado inicial")

	for i, op := range plan.Operations {
		stepDesc := fmt.Sprintf("Passo %d (%s %s)", op.StepNumber, op.Type, op.PartitionID)
		if op.StepNumber != i+1 && copyDirOK {
			copyDirOK = false
			copyDirDetail = fmt.Sprintf("%s: numeração de etapa fora de sequência (esperado %d).", stepDesc, i+1)
		}
		sp, ok := state[op.PartitionID]
		if !ok {
			if noOverlapOK {
				noOverlapOK = false
				noOverlapDetail = fmt.Sprintf("%s: partição inexistente no simulador.", stepDesc)
			}
			continue
		}
		if op.OldStartLBA != sp.startLBA || op.OldEndLBA != sp.endLBA {
			if noOverlapOK {
				noOverlapOK = false
				noOverlapDetail = fmt.Sprintf("%s: faixa inicial esperada [%d, %d], mas estado simulado está em [%d, %d].", stepDesc, op.OldStartLBA, op.OldEndLBA, sp.startLBA, sp.endLBA)
			}
		}
		if op.NewEndLBA < op.NewStartLBA {
			if inBoundsOK {
				inBoundsOK = false
				inBoundsDetail = fmt.Sprintf("%s: faixa destino inválida [%d, %d].", stepDesc, op.NewStartLBA, op.NewEndLBA)
			}
			continue
		}

		if op.OldEndLBA < op.OldStartLBA {
			if inBoundsOK {
				inBoundsOK = false
				inBoundsDetail = fmt.Sprintf("%s: faixa inicial inválida [%d, %d].", stepDesc, op.OldStartLBA, op.OldEndLBA)
			}
			continue
		}
		if _, isExt := beforeExtended[op.PartitionID]; isExt && op.Type != model.OpTrimGap {
			if copyDirOK {
				copyDirOK = false
				copyDirDetail = fmt.Sprintf("%s: contêiner estendido MBR %s não pode ser modificado.", stepDesc, op.PartitionID)
			}
			continue
		}

		oldLen := op.OldEndLBA - op.OldStartLBA + 1
		newLen := op.NewEndLBA - op.NewStartLBA + 1

		switch op.Type {
		case model.OpShrink:
			if op.NewStartLBA != op.OldStartLBA || op.NewEndLBA >= op.OldEndLBA {
				if copyDirOK {
					copyDirOK = false
					copyDirDetail = fmt.Sprintf("%s: shrink deve manter StartLBA e reduzir EndLBA.", stepDesc)
				}
			}
		case model.OpExtend:
			if op.NewStartLBA != op.OldStartLBA || op.NewEndLBA <= op.OldEndLBA {
				if copyDirOK {
					copyDirOK = false
					copyDirDetail = fmt.Sprintf("%s: extend deve manter StartLBA e aumentar EndLBA.", stepDesc)
				}
			}
		case model.OpMove:
			if newLen != oldLen {
				if copyDirOK {
					copyDirOK = false
					copyDirDetail = fmt.Sprintf("%s: move alterou comprimento de %d para %d setores.", stepDesc, oldLen, newLen)
				}
			}
			if oldLen > math.MaxUint64/logSize {
				if copyDirOK {
					copyDirOK = false
					copyDirDetail = fmt.Sprintf("%s: overflow ao calcular bytes a copiar (%d setores * %d bytes).", stepDesc, oldLen, logSize)
				}
			} else {
				wantCopyBytes := oldLen * logSize
				if op.BytesToCopy != wantCopyBytes {
					if copyDirOK {
						copyDirOK = false
						copyDirDetail = fmt.Sprintf("%s: bytes_to_copy=%d diverge do tamanho da partição (%d bytes).", stepDesc, op.BytesToCopy, wantCopyBytes)
					}
				}
			}
			if op.NewStartLBA > op.OldStartLBA {
				selfOverlap := op.NewStartLBA <= op.OldEndLBA
				if selfOverlap {
					if op.CopyDirection != model.CopyBackward || !op.SelfOverlaps {
						if copyDirOK {
							copyDirOK = false
							copyDirDetail = fmt.Sprintf("%s: movimento à direita com sobreposição exige CopyBackward e SelfOverlaps=true.", stepDesc)
						}
					}
				} else {
					if op.CopyDirection != model.CopyForward || op.SelfOverlaps {
						if copyDirOK {
							copyDirOK = false
							copyDirDetail = fmt.Sprintf("%s: movimento à direita sem sobreposição exige CopyForward e SelfOverlaps=false.", stepDesc)
						}
					}
				}
			} else if op.NewStartLBA < op.OldStartLBA {
				if op.CopyDirection != model.CopyForward {
					if copyDirOK {
						copyDirOK = false
						copyDirDetail = fmt.Sprintf("%s: movimento à esquerda exige CopyForward.", stepDesc)
					}
				}
			}
			if alignSectors > 1 && op.NewStartLBA%alignSectors != 0 && alignOK {
				alignOK = false
				alignDetail = fmt.Sprintf("%s: destino NewStartLBA=%d não está alinhado a %d setores.", stepDesc, op.NewStartLBA, alignSectors)
			}
		case model.OpTrimGap:
			// Does not change partition layout.
			continue
		default:
			if copyDirOK {
				copyDirOK = false
				copyDirDetail = fmt.Sprintf("%s: tipo de operação desconhecido: %s.", stepDesc, op.Type)
			}
		}

		// Apply operation to simulated state.
		sp.startLBA = op.NewStartLBA
		sp.endLBA = op.NewEndLBA

		// Verify minimum size constraint.
		bp := beforeByID[op.PartitionID]
		minBytes := effectiveMinSizeBytes(bp)
		newBytes := sp.lenSectors() * logSize
		beforeBytes := bp.LengthSectors() * logSize
		if minBytes > 0 && newBytes < minBytes && newBytes < beforeBytes && minSizeOK {
			minSizeOK = false
			minSizeDetail = fmt.Sprintf("%s: tamanho final %s ficou abaixo do mínimo seguro %s.", stepDesc, formatBytes(newBytes), formatBytes(minBytes))
		}

		checkState(stepDesc)
	}

	// SSD alignment check against BeforeDisk -> AfterDisk.
	for _, ap := range afterTop {
		bp, ok := beforeByID[ap.ID]
		if !ok {
			continue
		}
		moved := ap.StartLBA != bp.StartLBA
		resized := ap.LengthSectors() != bp.LengthSectors()
		if alignSectors > 1 {
			if moved && ap.StartLBA%alignSectors != 0 && alignOK {
				alignOK = false
				alignDetail = fmt.Sprintf("Partição movida %s com StartLBA=%d fora do alinhamento de %d setores.", ap.ID, ap.StartLBA, alignSectors)
			}
			if resized && ap.LengthSectors()%alignSectors != 0 && (ap.EndLBA+1)%alignSectors != 0 && alignOK {
				alignOK = false
				alignDetail = fmt.Sprintf("Partição redimensionada %s com comprimento=%d e EndLBA+1=%d fora do alinhamento de %d setores.", ap.ID, ap.LengthSectors(), ap.EndLBA+1, alignSectors)
			}
		}
		// Final min-size check as well.
		minBytes := effectiveMinSizeBytes(bp)
		afterBytes := ap.LengthSectors() * logSize
		beforeBytes := bp.LengthSectors() * logSize
		if minBytes > 0 && afterBytes < minBytes && afterBytes < beforeBytes && minSizeOK {
			minSizeOK = false
			minSizeDetail = fmt.Sprintf("Partição %s terminou com %s, abaixo do mínimo seguro %s.", ap.ID, formatBytes(afterBytes), formatBytes(minBytes))
		}
	}

	// Exact post-state check.
	exactOK := logicalUnchanged && extendedUnchanged && geometryErr == "" && len(afterTop) == len(state)
	exactDetail := "O resultado calculado etapa por etapa corresponde exatamente ao layout final previsto."
	if geometryErr != "" {
		exactDetail = geometryErr
	} else if !logicalUnchanged {
		exactDetail = "Partições lógicas MBR foram alteradas indevidamente entre BeforeDisk e AfterDisk."
	} else if !extendedUnchanged {
		exactDetail = "Contêiner estendido MBR foi alterado indevidamente entre BeforeDisk e AfterDisk."
	} else if len(afterTop) != len(state) {
		exactDetail = fmt.Sprintf("Quantidade de partições divergente: simulado=%d, AfterDisk=%d.", len(state), len(afterTop))
	} else {
		for _, ap := range afterTop {
			sp, ok := state[ap.ID]
			if !ok {
				exactOK = false
				exactDetail = fmt.Sprintf("Partição %s presente em AfterDisk mas ausente no simulador.", ap.ID)
				break
			}
			if sp.startLBA != ap.StartLBA || sp.endLBA != ap.EndLBA {
				exactOK = false
				exactDetail = fmt.Sprintf("Partição %s divergiu: simulado [%d, %d] vs AfterDisk [%d, %d].", ap.ID, sp.startLBA, sp.endLBA, ap.StartLBA, ap.EndLBA)
				break
			}
		}
	}

	// Order preservation check.
	orderOK := len(afterTop) == len(beforeOrder)
	orderDetail := "Ordem relativa de todas as partições preservada."
	if !orderOK {
		orderDetail = "Quantidade de partições de topo alterada."
	} else {
		for i, ap := range afterTop {
			if ap.ID != beforeOrder[i] {
				orderOK = false
				orderDetail = fmt.Sprintf("Ordem relativa violada na posição %d: esperado %s, obtido %s.", i, beforeOrder[i], ap.ID)
				break
			}
		}
	}

	// TRIM safety check.
	trimOK := true
	trimDetail := "Nenhuma faixa TRIM agendada ou todas as faixas são estritamente seguras."
	if len(plan.TrimRangesAfterCommit) > 0 {
		if !plan.BeforeDisk.IsSSD || !plan.BeforeDisk.TrimSupported {
			trimOK = false
			trimDetail = "Faixas TRIM emitidas para disco que não é SSD ou não suporta TRIM/UNMAP."
		} else {
			for _, tr := range plan.TrimRangesAfterCommit {
				if tr.StartLBA > tr.EndLBA || tr.StartLBA < firstUsable || tr.EndLBA > lastUsable {
					trimOK = false
					trimDetail = fmt.Sprintf("Faixa TRIM [%d, %d] fora dos limites utilizáveis [%d, %d].", tr.StartLBA, tr.EndLBA, firstUsable, lastUsable)
					break
				}
				for _, ap := range afterTop {
					if tr.StartLBA <= ap.EndLBA && tr.EndLBA >= ap.StartLBA {
						trimOK = false
						trimDetail = fmt.Sprintf("Faixa TRIM [%d, %d] sobrepõe a partição final %s [%d, %d].", tr.StartLBA, tr.EndLBA, ap.ID, ap.StartLBA, ap.EndLBA)
						break
					}
				}
				if !trimOK {
					break
				}
			}
		}
	}

	checks := []model.SafetyCheck{
		{Code: "NO_OVERLAP", Name: "Ausência de Sobreposição", Passed: noOverlapOK, Detail: noOverlapDetail},
		{Code: "IN_BOUNDS", Name: "Dentro dos Limites Utilizáveis", Passed: inBoundsOK, Detail: inBoundsDetail},
		{Code: "COPY_DIRECTION", Name: "Direção de Cópia Segura", Passed: copyDirOK, Detail: copyDirDetail},
		{Code: "MIN_SIZE", Name: "Tamanho Mínimo Seguro", Passed: minSizeOK, Detail: minSizeDetail},
		{Code: "SSD_ALIGNMENT", Name: "Alinhamento SSD 1 MiB", Passed: alignOK, Detail: alignDetail},
		{Code: "EXACT_POST_STATE", Name: "Estado Final Exato", Passed: exactOK, Detail: exactDetail},
		{Code: "TRIM_SAFETY", Name: "Segurança de TRIM/UNMAP", Passed: trimOK, Detail: trimDetail},
		{Code: "ORDER_PRESERVED", Name: "Ordem Relativa Preservada", Passed: orderOK, Detail: orderDetail},
	}

	plan.SafetyChecks = checks

	hash, err := computePlanHash(plan)
	if err != nil {
		plan.Verified = false
		return err
	}
	plan.PlanHash = hash
	if plan.PlanID == "" && len(hash) >= 12 {
		plan.PlanID = "plan-" + hash[:12]
	}

	var failures []string
	for _, c := range checks {
		if !c.Passed {
			failures = append(failures, fmt.Sprintf("[%s] %s", c.Code, c.Detail))
		}
	}
	if len(failures) > 0 {
		plan.Verified = false
		return fmt.Errorf("falha na verificação formal do plano: %s", strings.Join(failures, "; "))
	}

	plan.Verified = true
	return nil
}
