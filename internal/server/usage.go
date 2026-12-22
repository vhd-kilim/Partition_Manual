package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/vhd-kilim/Partition_Manual/internal/update"
	"github.com/vhd-kilim/Partition_Manual/internal/usage"
	"github.com/vhd-kilim/Partition_Manual/internal/win32"
)

func (s *Server) handleUsageScan(w http.ResponseWriter, r *http.Request) {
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
	p, err := findPartition(disk, req.PartitionID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	root := s.usageRoot
	if root == "" {
		if p.DriveLetter == "" {
			writeJSONError(w, http.StatusBadRequest, "Essa partição não tem letra no Windows. Dê uma letra a ela primeiro.")
			return
		}
		root = p.DriveLetter + `\`
	}
	s.respondJob(w, taskOptions{readOnly: true}, func(ctx context.Context, emit emitFunc) (string, error) {
		win32.EnableBackupPrivileges()
		tree, err := usage.Scan(ctx, root, func(bytes, files uint64) {
			emit(fmt.Sprintf("Medindo os arquivos... %d até agora.", files), min(bytes, p.UsedBytes), p.UsedBytes)
		})
		if err != nil {
			return "", err
		}
		s.mu.Lock()
		s.usage = tree
		s.mu.Unlock()
		return "Medição concluída.", nil
	})
}

func (s *Server) usageTree() (*usage.Tree, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.usage == nil {
		return nil, errors.New("Meça a partição primeiro.")
	}
	return s.usage, nil
}

func (s *Server) handleUsageList(w http.ResponseWriter, r *http.Request) {
	tree, err := s.usageTree()
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	list, err := tree.List(r.URL.Query()["in"])
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "Pasta não encontrada.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"listing": list, "largest": tree.Largest(), "denied": tree.Denied})
}

func (s *Server) handleUsageOpen(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	tree, err := s.usageTree()
	if err == nil {
		err = decodeJSON(w, r, maxSmallBodyBytes, &req)
	}
	if err == nil && !tree.Contains(req.Path) {
		err = errors.New("Pasta não encontrada.")
	}
	if err == nil {
		err = win32.ShowInExplorer(req.Path)
	}
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	rel, err := update.Default.Check(r.Context(), s.version)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "Não foi possível procurar atualizações agora. Confira a internet.")
		return
	}
	s.mu.Lock()
	s.release = rel
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"current": s.version, "release": rel})
}

func (s *Server) handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	rel := s.release
	s.mu.RUnlock()
	if rel == nil {
		writeJSONError(w, http.StatusConflict, "Não há atualização para instalar.")
		return
	}
	s.respondJob(w, taskOptions{readOnly: true}, func(ctx context.Context, emit emitFunc) (string, error) {
		dir, err := win32.ProtectedDir("Update")
		if err != nil {
			return "", err
		}
		path, err := update.Default.Download(ctx, rel, dir, func(done, total uint64) {
			emit(fmt.Sprintf("Baixando a versão %s...", rel.Version), done, total)
		})
		if err != nil {
			return "", err
		}
		if err := win32.StartInstaller(path); err != nil {
			return "", err
		}
		if s.opts.OnExit != nil {
			s.opts.OnExit()
		}
		return "Instalando. O programa abre de novo sozinho.", nil
	})
}
