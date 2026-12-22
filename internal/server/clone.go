package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/vhd-kilim/Partition_Manual/internal/disktools"
	"github.com/vhd-kilim/Partition_Manual/internal/engine"
	"github.com/vhd-kilim/Partition_Manual/internal/model"
	"github.com/vhd-kilim/Partition_Manual/internal/table"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

type cloneRequest struct {
	SourceDiskID string `json:"source_disk_id"`
	TargetDiskID string `json:"target_disk_id"`
	PartitionID  string `json:"partition_id"` // only this partition, into the gap at StartLBA
	StartLBA     uint64 `json:"start_lba"`
	UseAll       bool   `json:"use_all"`
	Verify       bool   `json:"verify"`
	ConfirmText  string `json:"confirm_text"`
}

type clonePreview struct {
	Parts     []disktools.ClonePart `json:"parts"`
	Bootable  bool                  `json:"bootable"` // the copy replaces the original disk
	CopyBytes uint64                `json:"copy_bytes"`
	Warnings  []string              `json:"warnings"`
}

func cloneable(parts []model.Partition) error {
	for _, p := range parts {
		if p.IsEncrypted && p.Filesystem != model.FSLUKS {
			return fmt.Errorf("A partição %s está protegida pelo BitLocker. Desative-o em Configurações > Privacidade e segurança > Criptografia do dispositivo, espere terminar e tente de novo.", p.DisplayName())
		}
	}
	return nil
}

func (s *Server) prepareClone(req cloneRequest) (src, dst model.Disk, pv clonePreview, err error) {
	if src, err = s.planDisk(req.SourceDiskID); err != nil {
		return
	}
	if dst, err = s.planDisk(req.TargetDiskID); err != nil {
		return
	}
	if req.TargetDiskID == "" || req.SourceDiskID == "" {
		return src, dst, pv, errors.New("Escolha o disco de origem e o de destino.")
	}
	pv.Warnings = []string{}
	if req.PartitionID != "" {
		p, err := findPartition(src, req.PartitionID)
		if err != nil {
			return src, dst, pv, err
		}
		if p.IsExtended {
			return src, dst, pv, errors.New("A partição estendida não pode ser copiada sozinha.")
		}
		if err := cloneable([]model.Partition{p}); err != nil {
			return src, dst, pv, err
		}
		if src.LogicalSectorSize != dst.LogicalSectorSize {
			return src, dst, pv, errors.New("Os discos usam setores de tamanhos diferentes e a cópia não funcionaria.")
		}
		from, to, err := gapAt(dst, req.StartLBA)
		if err != nil {
			return src, dst, pv, err
		}
		if to-from+1 < p.LengthSectors() {
			return src, dst, pv, fmt.Errorf("O espaço livre escolhido é menor que a partição %s. Diminua a partição ou escolha outro lugar.", p.DisplayName())
		}
		t := model.Partition{StartLBA: from, EndLBA: from + p.LengthSectors() - 1, Filesystem: p.Filesystem, Label: p.Label, GPTName: p.GPTName}
		grown := req.UseAll && p.Filesystem == model.FSNTFS && to > t.EndLBA
		if grown {
			t.EndLBA = to
		}
		t.SizeBytes = t.LengthSectors() * dst.LogicalSectorSize
		pv.Parts = []disktools.ClonePart{{Source: p, Target: t, Grown: grown}}
		if p.IsActiveOS {
			pv.Warnings = append(pv.Warnings, "A cópia guarda todos os arquivos do Windows, mas não liga o computador sozinha. Para isso, clone o disco inteiro.")
		}
	} else {
		if src.ID == dst.ID {
			return src, dst, pv, errors.New("A origem e o destino são o mesmo disco.")
		}
		for _, p := range dst.Partitions {
			if why := vital(s.disksSnapshot(), dst, p); why != "" {
				return src, dst, pv, fmt.Errorf("O disco de destino seria apagado, e a partição %s não pode ser: %s.", p.DisplayName(), why)
			}
		}
		if kind := table.ManagedDiskKind(dst); kind != "" {
			return src, dst, pv, fmt.Errorf("O disco de destino é gerenciado por %s. Tire-o de lá antes de usá-lo aqui.", kind)
		}
		if err := cloneable(src.Partitions); err != nil {
			return src, dst, pv, err
		}
		if pv.Parts, err = disktools.LayoutClone(src, dst, req.UseAll); err != nil {
			return src, dst, pv, err
		}
		pv.Bootable = disktools.HasSystem(src)
	}
	for _, c := range pv.Parts {
		switch {
		case c.Source.IsExtended:
		case c.Source.Filesystem == model.FSNTFS && c.Source.UsedKnown:
			pv.CopyBytes += c.Source.UsedBytes
		default:
			pv.CopyBytes += c.Source.SizeBytes
		}
	}
	return src, dst, pv, nil
}

func (s *Server) handleClonePreview(w http.ResponseWriter, r *http.Request) {
	var req cloneRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	_, _, pv, err := s.prepareClone(req)
	var small *disktools.TooSmallError
	if errors.As(err, &small) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": small.Error() + ".", "shrink_partition_id": small.Shrink.ID, "missing_bytes": small.MissingBytes})
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, pv)
}

func (s *Server) handleClone(w http.ResponseWriter, r *http.Request) {
	var req cloneRequest
	if err := decodeJSON(w, r, maxSmallBodyBytes, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Requisição inválida: %v", err))
		return
	}
	src, dst, pv, err := s.prepareClone(req)
	if err == nil {
		err = s.needPhysical()
	}
	if err == nil && req.PartitionID == "" { // only whole-disk copies erase something
		err = confirmed(req.ConfirmText)
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.respondJob(w, taskOptions{cancelable: true}, func(ctx context.Context, emit emitFunc) (string, error) {
		if req.PartitionID != "" {
			return s.clonePartition(ctx, src, dst, pv.Parts[0], req.Verify, emit)
		}
		return cloneDisk(ctx, src, dst, pv.Parts, req.Verify, emit)
	})
}

// copyParts copies the contents of parts from a frozen view of src to their places on out.
func copyParts(ctx context.Context, in, out engine.BlockDevice, src model.Disk, parts []disktools.ClonePart, extra []disktools.CopyItem, prepare func() error, verify bool, emit emitFunc) (string, error) {
	emit("Tirando uma foto do disco para copiar com ele em uso...", 0, 0)
	var sources []model.Partition
	var targets []model.Partition
	for _, c := range parts {
		if !c.Source.IsExtended {
			sources, targets = append(sources, c.Source), append(targets, c.Target)
		}
	}
	items, release, err := win32.OpenCloneSources(in, src, sources)
	if err != nil {
		return "", err
	}
	defer release()
	for i := range items {
		items[i].DstOff = targets[i].StartLBA * out.SectorSize()
	}
	if err := prepare(); err != nil {
		return "", err
	}
	res, err := disktools.Copy(ctx, out, append(extra, items...), verify, func(phase, name string, done, total uint64) {
		if phase == "verify" {
			emit("Conferindo a cópia...", done, total)
		} else {
			emit(fmt.Sprintf("Copiando %s...", name), done, total)
		}
	})
	if err != nil {
		return "", err
	}
	for i, p := range targets {
		if sources[i].Filesystem == model.FSNTFS {
			if _, err := engine.UpdateNTFSHiddenSectors(out, p.StartLBA*out.SectorSize(), out.SectorSize(), p.StartLBA); err != nil {
				return "", err
			}
		}
	}
	if res.Unreadable > 0 {
		return fmt.Sprintf(" ATENÇÃO: %s do disco de origem estavam ilegíveis e foram copiados em branco. Esse disco está com defeito: confira seus arquivos.", formatBytesPT(res.Unreadable)), out.Sync()
	}
	return "", out.Sync()
}

func growCopies(out engine.BlockDevice, parts []disktools.ClonePart) error {
	vc, ok := out.(engine.VolumeController)
	for _, c := range parts {
		if c.Grown && ok {
			if err := vc.ExtendFilesystem(c.Target, c.Target.SizeBytes); err != nil {
				return fmt.Errorf("a cópia está completa, mas não ocupou o espaço extra: %w", err)
			}
		}
	}
	return nil
}

// cloneDisk makes dst a copy of src. The table of dst is the last thing to be written, so an
// interrupted copy leaves an empty disk instead of a broken one.
func cloneDisk(ctx context.Context, src, dst model.Disk, parts []disktools.ClonePart, verify bool, emit emitFunc) (string, error) {
	in, err := win32.OpenPhysicalDisk(src.DiskNumber, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	if err := disktools.CheckUnchanged(in, src); err != nil {
		return "", err
	}
	out, err := win32.OpenPhysicalDisk(dst.DiskNumber, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Close() }()
	sector := out.SectorSize()

	var extra []disktools.CopyItem
	if src.TableType == model.TableMBR {
		if extra, err = mbrExtras(in, src); err != nil {
			return "", err
		}
	}
	prepare := func() error {
		emit("Apagando o disco de destino...", 0, 0)
		return changeOn(out, dst, 0, dst.TotalSectors-1, func(dev engine.BlockDevice) error {
			return disktools.ClearRange(dev, 0, dst.TotalSectors*sector)
		})
	}
	notes, err := copyParts(ctx, in, out, src, parts, extra, prepare, verify, emit)
	if err != nil {
		return "", err
	}

	emit("Finalizando...", 0, 0)
	vc, ok := out.(engine.VolumeController)
	if !ok {
		return "", errors.New("este disco não pode ser alterado")
	}
	// First as a disk of its own, so that Windows accepts it and can grow the filesystem.
	if err := disktools.WriteCloneTable(in, out, src, parts, false); err != nil {
		return "", err
	}
	if err := vc.RefreshOSPartitionTable(); err != nil {
		return "", err
	}
	if err := growCopies(out, parts); err != nil {
		return "", err
	}
	if !disktools.HasSystem(src) {
		return "Clonagem concluída. Os dois discos já podem ser usados." + notes, nil
	}

	// The copy of a system disk must look exactly like the original to the boot loader. Windows
	// does not use two identical disks at once, so the copy goes offline until it is alone.
	unlock, err := vc.LockAndDismountVolumes(0, dst.TotalSectors-1)
	if err != nil {
		return "", fmt.Errorf("um programa abriu o disco de destino; feche-o e clone de novo: %w", err)
	}
	if err := errors.Join(unlock(), win32.TakeOffline(out)); err != nil {
		return "", err
	}
	if err := disktools.WriteCloneTable(in, out, src, parts, true); err != nil {
		return "", err
	}
	return "Clonagem concluída. Agora desligue o computador, tire o disco antigo (ou desconecte o cabo dele) e ligue só com o novo. Não ligue com os dois na primeira vez: eles são idênticos." + notes, nil
}

// mbrExtras lists what an MBR disk keeps outside its partitions: boot code after the first sector
// and the chain that describes the logical partitions.
func mbrExtras(in engine.BlockDevice, src model.Disk) ([]disktools.CopyItem, error) {
	tbl, err := table.ParseMBR(in, src.TotalSectors, in.SectorSize())
	if err != nil {
		return nil, err
	}
	sector := in.SectorSize()
	first := uint64(2048)
	var out []disktools.CopyItem
	add := func(start, count uint64) {
		out = append(out, disktools.CopyItem{Name: "tabela", Src: in, SrcOff: start * sector, DstOff: start * sector, Ranges: []disktools.Range{{Off: 0, Len: count * sector}}})
	}
	for _, p := range src.Partitions {
		first = min(first, p.StartLBA)
		if p.IsExtended {
			add(p.StartLBA, 1)
		}
	}
	if first > 1 {
		add(1, first-1)
	}
	for _, l := range tbl.Logical {
		add(l.EBRLBA, 1)
	}
	return out, nil
}

// clonePartition copies one partition into free space. It only becomes visible once complete.
func (s *Server) clonePartition(ctx context.Context, src, dst model.Disk, c disktools.ClonePart, verify bool, emit emitFunc) (string, error) {
	in, err := win32.OpenPhysicalDisk(src.DiskNumber, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := win32.OpenPhysicalDisk(dst.DiskNumber, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Close() }()
	if err := disktools.CheckUnchanged(in, src); err != nil {
		return "", err
	}
	prepare := func() error {
		return errors.Join(win32.BringOnline(out), disktools.CheckUnchanged(out, dst))
	}
	notes, err := copyParts(ctx, in, out, src, []disktools.ClonePart{c}, nil, prepare, verify, emit)
	if err != nil {
		return "", err
	}
	emit("Finalizando...", 0, 0)
	err = changeOn(out, dst, c.Target.StartLBA, c.Target.EndLBA, func(dev engine.BlockDevice) error {
		var err error
		c.Target, err = disktools.AddPartition(dev, dst, c.Target)
		return err
	})
	if err != nil {
		return "", err
	}
	if err := growCopies(out, []disktools.ClonePart{c}); err != nil {
		return "", err
	}
	switch c.Source.Filesystem {
	case model.FSNTFS, model.FSFAT32, model.FSExFAT:
		err = s.finishVolume(dst, c.Target, "", "", "", false, emit)
	}
	return "Partição copiada." + notes, err
}
