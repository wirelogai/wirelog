package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"wirelog/internal/backup"
	"wirelog/internal/service"
)

// Backups reports on backups and starts them.
type Backups interface {
	Status() backup.Status
	Start() error
}

// InstanceHandler manages settings that belong to the whole instance.
type InstanceHandler struct {
	Instance *service.InstanceService
	Erasures *service.ErasureService
	// Backups is nil when backups are not set up.
	Backups Backups
}

// RotateAdminKey replaces the instance admin key and returns the new one once.
func (h *InstanceHandler) RotateAdminKey(w http.ResponseWriter, r *http.Request) {
	key, err := h.Instance.RotateAdminKey(r.Context())
	if err != nil {
		log.Printf("rotate admin key: %v", err)
		http.Error(w, `{"error":"failed to create admin key"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"admin_key": key})
}

// SetPublicURL stores the address that browsers send events to.
func (h *InstanceHandler) SetPublicURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PublicURL string `json:"public_url"`
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	err = h.Instance.SetPublicURL(r.Context(), req.PublicURL)
	if errors.Is(err, service.ErrPublicURL) {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		log.Printf("set public address: %v", err)
		http.Error(w, `{"error":"failed to save the address"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// backupState adds what the bucket still lacks to the state of backups.
type backupState struct {
	backup.Status

	// ErasuresWaiting counts erasures that a restore would undo.
	ErasuresWaiting int `json:"erasures_waiting"`
}

// GetBackup returns the state of backups.
func (h *InstanceHandler) GetBackup(w http.ResponseWriter, r *http.Request) {
	h.writeBackup(w, r, http.StatusOK)
}

// StartBackup starts a backup and answers at once. GetBackup tells when it is done.
func (h *InstanceHandler) StartBackup(w http.ResponseWriter, r *http.Request) {
	err := backup.ErrDisabled
	if h.Backups != nil {
		err = h.Backups.Start()
	}
	if err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	h.writeBackup(w, r, http.StatusAccepted)
}

func (h *InstanceHandler) writeBackup(w http.ResponseWriter, r *http.Request, status int) {
	state, err := h.backup(r.Context())
	if err != nil {
		log.Printf("backup status: %v", err)
		http.Error(w, `{"error":"failed to read the backup status"}`, http.StatusInternalServerError)
		return
	}
	writeJSON(w, status, state)
}

func (h *InstanceHandler) backup(ctx context.Context) (backupState, error) {
	if h.Backups == nil {
		return backupState{Status: backup.Status{State: backup.StateDisabled}}, nil
	}
	waiting, err := h.Erasures.CountWaitingForBucket(ctx)
	if err != nil {
		return backupState{}, err //nolint:wrapcheck // the service adds the operation
	}
	return backupState{Status: h.Backups.Status(), ErasuresWaiting: waiting}, nil
}
