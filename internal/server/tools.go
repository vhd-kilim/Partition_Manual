package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/planner"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

type toolRequest struct {
	DiskID      string               `json:"disk_id"`
	PartitionID string               `json:"partition_id"`
	StartLBA    uint64               `json:"start_lba"` // of a gap or of a lost partition
	SizeBytes   uint64               `json:"size_bytes"`
	Filesystem  model.FilesystemType `json:"filesystem"`
	Label       string               `json:"label"`
	Letter      string               `json:"letter"` // "" chooses one, "none" leaves it without
	Full        bool                 `json:"full"`   // slow format, checking the whole surface
	ConfirmText string               `json:"confirm_text"`
}

// tool is prepared (and refused) at once and then runs in the background.
type tool func(s *Server, disk model.Disk, req toolRequest) (func(ctx context.Context, emit emitFunc) (string, error), error)

var tools = map[string]tool{
	"create":  toolCreate,
	"delete":  toolDelete,
	"format":  toolFormat,
	"letter":  toolLetter,
	"label":   toolLabel,
	"init":    toolInit,
	"convert": toolConvert,
	"restore": toolRestore,
}

func (s *Server) handleTool(w http.ResponseWriter, r *http.Request) {
	run, ok := tools[r.PathValue("tool")]
	if !ok {
		writeJSONError(w, http.StatusNotFound, "Ferramenta desconhecida.")
		return
	}
	var req toolRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.planDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if kind := table.ManagedDiskKind(disk); kind != "" {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Este disco é gerenciado por %s e não pode ser alterado por este programa.", kind))
		return
	}
	job, err := run(s, disk, req)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.respondJob(w, taskOptions{}, job)
}

func (s *Server) respondJob(w http.ResponseWriter, o taskOptions, run func(ctx context.Context, emit emitFunc) (string, error)) {
	id, err := s.startTask(o, run)
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job_id": id})
}

func findPartition(disk model.Disk, id string) (model.Partition, error) {
	for _, p := range disk.Partitions {
		if p.ID == id {
			return p, nil
		}
	}
	return model.Partition{}, errors.New("Escolha uma partição.")
}

// vital explains why a partition cannot be erased while Windows runs from this computer, or "".
func vital(disks []model.Disk, disk model.Disk, p model.Partition) string {
	if p.IsActiveOS {
		return "é onde está o Windows em uso"
	}
	boots := func(q model.Partition) bool { return q.OSRole == model.RoleEFI || q.MBRBootable }
	if !boots(p) {
		return ""
	}
	for _, d := range disks {
		hasOS, hasBoot := false, false
		for _, q := range d.Partitions {
			hasOS = hasOS || q.IsActiveOS
			hasBoot = hasBoot || boots(q)
		}
		if hasOS && (d.ID == disk.ID || !hasBoot) {
			return "é ela que faz o computador iniciar o Windows"
		}
	}
	return ""
}

func (s *Server) erasable(disk model.Disk, req toolRequest) (model.Partition, error) {
	p, err := findPartition(disk, req.PartitionID)
	if err != nil {
		return p, err
	}
	if why := vital(s.disksSnapshot(), disk, p); why != "" {
		return p, fmt.Errorf("A partição %s não pode ser apagada: %s.", p.DisplayName(), why)
	}
	return p, confirmed(req.ConfirmText)
}

func cleanLabel(fs model.FilesystemType, label string) (string, error) {
	label = strings.TrimSpace(label)
	limit := 32
	if fs == model.FSFAT32 || fs == model.FSExFAT {
		limit = 11
	}
	if utf8.RuneCountInString(label) > limit {
		return "", fmt.Errorf("O nome pode ter no máximo %d caracteres nesse formato.", limit)
	}
	if strings.ContainsAny(label, "*?/\\|,;:+=<>[]\"\t\r\n") && fs != model.FSNTFS || strings.ContainsAny(label, "\r\n\t") {
		return "", errors.New("O nome tem caracteres que esse formato não aceita.")
	}
	return label, nil
}

func cleanLetter(letter string) (string, error) {
	l := strings.ToUpper(strings.TrimRight(strings.TrimSpace(letter), `:\`))
	switch {
	case l == "" || l == "NONE":
		return strings.ToLower(l), nil
	case len(l) == 1 && l[0] >= 'A' && l[0] <= 'Z':
		return l + ":", nil
	}
	return "", errors.New("Letra de unidade inválida.")
}

func formattable(fs model.FilesystemType, size uint64) error {
	switch fs {
	case model.FSNTFS, model.FSExFAT:
		return nil
	case model.FSFAT32:
		if size > 32<<30 {
			return errors.New("O Windows só formata em FAT32 até 32 GB. Para esse tamanho, use exFAT ou NTFS.")
		}
		return nil
	}
	return errors.New("Escolha NTFS, exFAT ou FAT32.")
}

// change opens the disk, makes sure it is still as shown, and edits its partition table while the
// volumes in [start, end] are locked. Windows then picks up the new table.
func (s *Server) change(disk model.Disk, start, end uint64, edit func(dev engine.BlockDevice) error) error {
	dev, err := s.openDisk(disk, true)
	if err != nil {
		return err
	}
	defer func() { _ = dev.Close() }()
	return changeOn(dev, disk, start, end, edit)
}

func changeOn(dev engine.BlockDevice, disk model.Disk, start, end uint64, edit func(dev engine.BlockDevice) error) error {
	if err := win32.BringOnline(dev); err != nil {
		return err
	}
	if err := disktools.CheckUnchanged(dev, disk); err != nil {
		return err
	}
	vc, ok := dev.(engine.VolumeController)
	if !ok {
		return errors.New("este disco não pode ser alterado")
	}
	unlock, err := vc.LockAndDismountVolumes(start, end)
	if err != nil {
		return fmt.Errorf("há arquivos ou programas abertos nessa partição; feche-os e tente de novo: %w", err)
	}
	editErr := edit(dev)
	return errors.Join(editErr, unlock(), vc.RefreshOSPartitionTable())
}

// finishVolume formats (unless fs is empty) and chooses the letter of a partition just added.
func (s *Server) finishVolume(disk model.Disk, p model.Partition, fs model.FilesystemType, label, letter string, full bool, emit emitFunc) error {
	if s.modeSnapshot() != "physical" {
		return nil
	}
	sector := disk.LogicalSectorSize
	if fs != "" {
		err := win32.FormatPartition(disk.DiskNumber, sector, p, fs, label, !full, func(pct int) {
			emit("Formatando...", uint64(pct), 100)
		})
		if err != nil {
			return fmt.Errorf("a partição existe, mas não foi formatada: %w", err)
		}
	}
	switch letter {
	case "none":
		return win32.SetDriveLetter(disk.DiskNumber, sector, p, "")
	case "":
		if win32.VolumeLetters(disk.DiskNumber)[p.StartLBA*sector] != "" {
			return nil
		}
		free := win32.FreeDriveLetters()
		if len(free) == 0 {
			return nil
		}
		letter = free[0]
	}
	return win32.SetDriveLetter(disk.DiskNumber, sector, p, letter)
}

func gapAt(disk model.Disk, start uint64) (from, to uint64, err error) {
	for _, g := range disk.Gaps {
		if g.StartLBA == start {
			if from, to, ok := disktools.AlignedFree(disk, g); ok {
				return from, to, nil
			}
			return 0, 0, errors.New("Esse espaço livre é pequeno demais.")
		}
	}
	return 0, 0, errors.New("Escolha um espaço não alocado.")
}

func toolCreate(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	from, to, err := gapAt(disk, req.StartLBA)
	if err != nil {
		return nil, err
	}
	sector, align := disk.LogicalSectorSize, disk.AlignSectors()
	if req.SizeBytes > 0 {
		want := (req.SizeBytes/sector + align - 1) / align * align
		if want < to-from+1 {
			to = from + want - 1
		}
	}
	if disk.TableType == model.TableMBR && to > 1<<32-1 {
		to = (1<<32)/align*align - 1
	}
	size := (to - from + 1) * sector
	if size < 8*model.OneMiB {
		return nil, errors.New("Uma partição precisa de pelo menos 8 MB.")
	}
	if err := formattable(req.Filesystem, size); err != nil {
		return nil, err
	}
	label, err := cleanLabel(req.Filesystem, req.Label)
	if err != nil {
		return nil, err
	}
	letter, err := cleanLetter(req.Letter)
	if err != nil {
		return nil, err
	}
	return func(_ context.Context, emit emitFunc) (string, error) {
		emit("Criando a partição...", 0, 0)
		p := model.Partition{StartLBA: from, EndLBA: to, SizeBytes: size, Filesystem: req.Filesystem, Label: label}
		err := s.change(disk, from, to, func(dev engine.BlockDevice) error {
			if err := disktools.ClearRange(dev, from*sector, size); err != nil {
				return err
			}
			var err error
			p, err = disktools.AddPartition(dev, disk, p)
			return err
		})
		if err != nil {
			return "", err
		}
		return "Partição criada.", s.finishVolume(disk, p, req.Filesystem, label, letter, req.Full, emit)
	}, nil
}

func toolDelete(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	p, err := s.erasable(disk, req)
	if err != nil {
		return nil, err
	}
	return func(_ context.Context, emit emitFunc) (string, error) {
		emit("Apagando a partição...", 0, 0)
		return "Partição apagada. Se foi engano, use Recuperar antes de gravar qualquer coisa nesse espaço.", s.change(disk, p.StartLBA, p.EndLBA, func(dev engine.BlockDevice) error {
			return disktools.DeletePartition(dev, disk, p)
		})
	}, nil
}

func (s *Server) needPhysical() error {
	if s.modeSnapshot() != "physical" {
		return errors.New("Isso só pode ser feito nos discos do computador.")
	}
	return nil
}

func toolFormat(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	p, err := s.erasable(disk, req)
	if err != nil {
		return nil, err
	}
	if p.IsExtended {
		return nil, errors.New("A partição estendida é só uma caixa para as lógicas e não pode ser formatada.")
	}
	if err := errors.Join(s.needPhysical(), formattable(req.Filesystem, p.SizeBytes)); err != nil {
		return nil, err
	}
	label, err := cleanLabel(req.Filesystem, req.Label)
	if err != nil {
		return nil, err
	}
	return func(_ context.Context, emit emitFunc) (string, error) {
		emit("Formatando...", 0, 0)
		return "Partição formatada.", win32.FormatPartition(disk.DiskNumber, disk.LogicalSectorSize, p, req.Filesystem, label, !req.Full, func(pct int) {
			emit("Formatando...", uint64(pct), 100)
		})
	}, nil
}

func toolLetter(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	p, err := findPartition(disk, req.PartitionID)
	if err != nil {
		return nil, err
	}
	if p.IsActiveOS {
		return nil, errors.New("A letra do Windows em uso não pode ser trocada: os programas instalados deixariam de abrir.")
	}
	letter, err := cleanLetter(req.Letter)
	if err != nil {
		return nil, err
	}
	if letter == "" {
		return nil, errors.New("Escolha uma letra.")
	}
	if letter == "none" {
		letter = ""
	}
	return func(context.Context, emitFunc) (string, error) {
		return "Letra alterada.", win32.SetDriveLetter(disk.DiskNumber, disk.LogicalSectorSize, p, letter)
	}, s.needPhysical()
}

func toolLabel(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	p, err := findPartition(disk, req.PartitionID)
	if err != nil {
		return nil, err
	}
	label, err := cleanLabel(p.Filesystem, req.Label)
	if err != nil {
		return nil, err
	}
	return func(context.Context, emitFunc) (string, error) {
		return "Nome alterado.", win32.SetVolumeLabel(disk.DiskNumber, disk.LogicalSectorSize, p, label)
	}, s.needPhysical()
}

func toolInit(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	if len(disk.Partitions) > 0 {
		return nil, errors.New("Este disco já tem partições.")
	}
	if err := confirmed(req.ConfirmText); err != nil {
		return nil, err
	}
	return func(_ context.Context, emit emitFunc) (string, error) {
		emit("Inicializando o disco...", 0, 0)
		return "Disco inicializado. Agora crie uma partição no espaço livre.", s.change(disk, 0, disk.TotalSectors-1, disktools.InitDisk)
	}, nil
}

func toolConvert(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	if disk.TableType != model.TableMBR {
		return nil, errors.New("Este disco já é GPT.")
	}
	if err := confirmed(req.ConfirmText); err != nil {
		return nil, err
	}
	for _, d := range []model.Disk{disk} {
		for _, p := range d.Partitions {
			if p.IsActiveOS {
				return func(ctx context.Context, emit emitFunc) (string, error) {
					emit("Conferindo se o disco pode ser convertido...", 0, 0)
					if err := win32.ConvertRunningDiskToGPT(ctx, disk.DiskNumber, true); err != nil {
						return "", err
					}
					emit("Convertendo o disco do Windows...", 0, 0)
					return "Disco convertido para GPT. Ao reiniciar, entre na configuração da placa-mãe (BIOS) e troque o modo de inicialização de Legacy/CSM para UEFI. Sem isso o Windows não liga.", win32.ConvertRunningDiskToGPT(ctx, disk.DiskNumber, false)
				}, s.needPhysical()
			}
		}
	}
	if disktools.HasSystem(disk) {
		return nil, errors.New("Este disco tem um sistema que inicia no modo antigo (BIOS) e deixaria de ligar. Converta-o a partir do próprio Windows que está nele.")
	}
	if err := disktools.CheckConvertToGPT(disk); err != nil {
		return nil, err
	}
	return func(_ context.Context, emit emitFunc) (string, error) {
		emit("Convertendo o disco para GPT...", 0, 0)
		letters := win32.VolumeLetters(disk.DiskNumber)
		err := s.change(disk, 0, disk.TotalSectors-1, func(dev engine.BlockDevice) error {
			return disktools.ConvertToGPT(dev, disk)
		})
		win32.RestoreLetters(disk.DiskNumber, letters)
		return "Disco convertido para GPT. Os arquivos continuam no lugar.", err
	}, nil
}

func (s *Server) handleLostScan(w http.ResponseWriter, r *http.Request) {
	var req toolRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.findDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.respondJob(w, taskOptions{readOnly: true}, func(ctx context.Context, emit emitFunc) (string, error) {
		dev, err := s.openDisk(disk, false)
		if err != nil {
			return "", err
		}
		defer func() { _ = dev.Close() }()
		if err := disktools.CheckUnchanged(dev, disk); err != nil {
			return "", err
		}
		s.mu.Lock()
		s.lostDisk, s.lost = disk.ID, []disktools.Lost{}
		s.mu.Unlock()
		count := 0
		err = disktools.FindLost(ctx, dev, disk, func(l disktools.Lost) {
			count++
			s.mu.Lock()
			s.lost = append(s.lost, l)
			s.mu.Unlock()
		}, func(done, total uint64) {
			emit(fmt.Sprintf("Procurando partições perdidas... %d encontradas.", count), done*disk.LogicalSectorSize, total*disk.LogicalSectorSize)
		})
		return fmt.Sprintf("Busca concluída: %d encontradas.", count), err
	})
}

func (s *Server) handleLostList(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	list := s.lost
	if list == nil || s.lostDisk != r.URL.Query().Get("disk_id") {
		list = []disktools.Lost{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"found": list})
}

func toolRestore(s *Server, disk model.Disk, req toolRequest) (func(context.Context, emitFunc) (string, error), error) {
	if disk.TableType != model.TableGPT && disk.TableType != model.TableMBR {
		return nil, errors.New("A tabela deste disco se perdeu. Clique em Inicializar disco (isso não apaga os arquivos das partições perdidas) e depois recupere-as.")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, l := range s.lost {
		if s.lostDisk == disk.ID && l.StartLBA == req.StartLBA {
			return func(_ context.Context, emit emitFunc) (string, error) {
				emit("Recuperando a partição...", 0, 0)
				p := l.Partition()
				err := s.change(disk, l.StartLBA, l.EndLBA, func(dev engine.BlockDevice) error {
					var err error
					p, err = disktools.AddPartition(dev, disk, p)
					return err
				})
				if err != nil {
					return "", err
				}
				if p.Filesystem == model.FSNTFS || p.Filesystem == model.FSFAT32 || p.Filesystem == model.FSExFAT {
					err = s.finishVolume(disk, p, "", "", "", false, emit)
				}
				return "Partição recuperada. Copie os arquivos importantes para outro disco assim que puder.", err
			}, nil
		}
	}
	return nil, errors.New("Faça a busca de novo antes de recuperar.")
}

// --- More space for a partition ---

type donor struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available uint64 `json:"available"`
}

type growRequest struct {
	DiskID      string `json:"disk_id"`
	PartitionID string `json:"partition_id"`
	AmountBytes uint64 `json:"amount_bytes"`
	DonorID     string `json:"donor_id"` // "" chooses the best
}

func growSources(disk model.Disk, targetID string) (free uint64, donors []donor) {
	donors = []donor{}
	for _, g := range disk.Gaps {
		if g.SizeBytes >= model.OneMiB {
			free += g.SizeBytes
		}
	}
	for _, p := range disk.Partitions {
		if p.ID == targetID || p.Filesystem != model.FSNTFS || p.IsLogical || p.OSRole == model.RoleWinRE || p.MinSizeBytes == 0 || p.MinSizeBytes+model.OneMiB >= p.SizeBytes {
			continue
		}
		donors = append(donors, donor{p.ID, p.DisplayName(), p.SizeBytes - p.MinSizeBytes})
	}
	sort.Slice(donors, func(i, j int) bool { return donors[i].Available > donors[j].Available })
	return free, donors
}

func (s *Server) handleGrowOptions(w http.ResponseWriter, r *http.Request) {
	disk, err := s.findDisk(r.URL.Query().Get("disk_id"))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	free, donors := growSources(disk, r.URL.Query().Get("partition_id"))
	writeJSON(w, http.StatusOK, map[string]any{"free": free, "donors": donors})
}

// handlePlanGrow finds a way to give a partition more space: first what is free on the disk, then
// another partition with room to spare. Ways that need no restart are preferred.
func (s *Server) handlePlanGrow(w http.ResponseWriter, r *http.Request) {
	var req growRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	disk, err := s.planDisk(req.DiskID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	target, err := findPartition(disk, req.PartitionID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	free, donors := growSources(disk, target.ID)
	var best *model.Plan
	var firstErr error
	try := func(plan *model.Plan, err error) bool {
		if err == nil {
			err = s.checkShrinks(r.Context(), disk, plan)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return false
		}
		if best == nil || plan.ExecutionMode == model.ExecOnline {
			best = plan
		}
		return best.ExecutionMode == model.ExecOnline
	}
	done := false
	if req.DonorID == "" && free >= req.AmountBytes {
		done = try(planner.PlanResize(disk, model.ResizeRequest{PartitionID: target.ID, NewSizeBytes: target.SizeBytes + req.AmountBytes, AllowMovingSystemPartitions: true, PreferOnlineMode: true}))
	}
	for _, d := range donors {
		if done || (req.DonorID != "" && d.ID != req.DonorID) || d.Available+free < req.AmountBytes {
			continue
		}
		done = try(planner.PlanTransfer(disk, model.TransferRequest{SourcePartitionID: d.ID, TargetPartitionID: target.ID, AmountBytes: req.AmountBytes, UseExistingFreeFirst: true, AllowMovingSystemPartitions: true, PreferOnlineMode: true}))
	}
	if best == nil {
		if firstErr == nil {
			firstErr = errors.New("Não há tanto espaço sobrando neste disco. Peça menos, libere espaço ou clone para um disco maior.")
		}
		writeJSONError(w, http.StatusBadRequest, firstErr.Error())
		return
	}
	s.storePlan(best)
	writeJSON(w, http.StatusOK, best)
}

func (s *Server) handleLetters(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"free": win32.FreeDriveLetters()})
}
